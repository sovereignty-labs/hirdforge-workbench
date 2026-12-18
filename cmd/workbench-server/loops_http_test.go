package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/loops"
)

// loopHarness is a Server with loop routes on a private mux plus one thread.
type loopHarness struct {
	t        *testing.T
	srv      *Server
	url      string
	threadID string
	worktree string
	client   *http.Client
	h        *testServer
}

func newLoopHarness(t *testing.T, hooks func(*Server) loops.Hooks) *loopHarness {
	t.Helper()
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), nil)
	if hooks == nil {
		h.srv.initLoopsEngine()
	} else {
		h.srv.loopsEngine = loops.NewEngine(hooks(h.srv))
	}
	mux := http.NewServeMux()
	h.srv.registerLoopRoutes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return &loopHarness{t: t, srv: h.srv, url: ts.URL, threadID: str(th, "id"),
		worktree: str(th, "worktree_path"), client: ts.Client(), h: h}
}

func (lh *loopHarness) do(method, path string, body any) (int, map[string]any) {
	lh.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			lh.t.Fatalf("marshal: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	return loopReq(lh.t, lh.client, method, lh.url+path, rdr)
}

func loopReq(t *testing.T, c *http.Client, method, url string, body io.Reader) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func (lh *loopHarness) start(body map[string]any) (int, map[string]any) {
	lh.t.Helper()
	return lh.do(http.MethodPost, "/api/v1/threads/"+lh.threadID+"/loops", body)
}

// waitStatus polls GET /loops/{id} until the loop reaches want.
func (lh *loopHarness) waitStatus(loopID, want string) map[string]any {
	lh.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var last map[string]any
	for time.Now().Before(deadline) {
		code, body := lh.do(http.MethodGet, "/api/v1/loops/"+loopID, nil)
		if code == http.StatusOK {
			last = body
			if str(obj(body, "loop"), "status") == want {
				return body
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	lh.t.Fatalf("loop %s did not reach %q (last = %v)", loopID, want, last)
	return nil
}

func iterPhases(body map[string]any) []string {
	var out []string
	raw, _ := body["iterations"].([]any)
	for _, it := range raw {
		m, _ := it.(map[string]any)
		p, _ := m["phase"].(string)
		if passed, _ := m["passed"].(bool); passed {
			p += ":pass"
		} else {
			p += ":fail"
		}
		out = append(out, p)
	}
	return out
}

func TestLoopHTTP_VerifyUntilGreen_PassesFirstTry(t *testing.T) {
	var turns atomic.Int32
	lh := newLoopHarness(t, func(s *Server) loops.Hooks {
		hk := s.loopHooks() // real RunCheck, real persistence
		hk.RunTurn = func(context.Context, string, string) (loops.TurnResult, error) {
			turns.Add(1)
			return loops.TurnResult{}, nil
		}
		return hk
	})
	code, run := lh.start(map[string]any{"kind": "verify-until-green", "goal": "green", "verify_command": "true"})
	if code != http.StatusCreated {
		t.Fatalf("start = %d %v", code, run)
	}
	id := str(run, "id")
	if !strings.HasPrefix(id, "loop_") || str(run, "thread_id") != lh.threadID || str(run, "kind") != "verify-until-green" {
		t.Fatalf("unexpected run: %v", run)
	}
	done := lh.waitStatus(id, "completed")
	if got := iterPhases(done); len(got) != 1 || got[0] != "verify:pass" {
		t.Fatalf("phases = %v, want [verify:pass]", got)
	}
	if str(obj(done, "loop"), "finished_at") == "" {
		t.Fatalf("finished_at not set: %v", done)
	}
	// Absence of side effect: a first-try pass never runs an agent turn.
	if n := turns.Load(); n != 0 {
		t.Fatalf("RunTurn called %d times on a passing verify", n)
	}
	// The durable event log carries the terminal event.
	if !loopHasEvent(lh.srv, "loop.completed") {
		t.Fatalf("no loop.completed event in the durable log")
	}
}

// loopHasEvent polls briefly: the row update precedes the durable event write.
func loopHasEvent(srv *Server, kind string) bool {
	deadline := time.Now().Add(3 * time.Second)
	for {
		for _, e := range srv.store.ListEvents() {
			if e.Kind == kind {
				return true
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLoopHTTP_VerifyUntilGreen_RepairsAndPasses(t *testing.T) {
	var mu sync.Mutex
	var prompts []string
	lh := newLoopHarness(t, func(s *Server) loops.Hooks {
		hk := s.loopHooks()
		hk.RunTurn = func(_ context.Context, threadID, prompt string) (loops.TurnResult, error) {
			mu.Lock()
			prompts = append(prompts, prompt)
			mu.Unlock()
			th, _ := s.store.GetThread(threadID)
			if err := os.WriteFile(filepath.Join(th.WorktreePath, "fixed.txt"), []byte("ok"), 0o644); err != nil {
				return loops.TurnResult{}, err
			}
			return loops.TurnResult{TurnID: "stub", Summary: "created fixed.txt"}, nil
		}
		return hk
	})
	code, run := lh.start(map[string]any{
		"kind": "verify-until-green", "goal": "create fixed.txt",
		"verify_command": "test -f fixed.txt", "max_iterations": 3,
	})
	if code != http.StatusCreated {
		t.Fatalf("start = %d %v", code, run)
	}
	done := lh.waitStatus(str(run, "id"), "completed")
	want := []string{"verify:fail", "repair:pass", "verify:pass"}
	got := iterPhases(done)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("phases = %v, want %v", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(prompts) != 1 || !strings.Contains(prompts[0], "test -f fixed.txt") || !strings.Contains(prompts[0], "create fixed.txt") {
		t.Fatalf("repair prompt = %q", prompts)
	}
	if _, err := os.Stat(filepath.Join(lh.worktree, "fixed.txt")); err != nil {
		t.Fatalf("check ran outside the worktree or repair did not land: %v", err)
	}
}

func TestLoopHTTP_CancelActiveLoop(t *testing.T) {
	entered := make(chan struct{}, 1)
	lh := newLoopHarness(t, func(s *Server) loops.Hooks {
		hk := s.loopHooks()
		hk.RunCheck = func(ctx context.Context, _, _ string) (loops.CheckResult, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return loops.CheckResult{}, ctx.Err()
		}
		return hk
	})
	code, run := lh.start(map[string]any{"kind": "verify-until-green", "verify_command": "sleep 100"})
	if code != http.StatusCreated {
		t.Fatalf("start = %d %v", code, run)
	}
	id := str(run, "id")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("check never started")
	}
	code, body := lh.do(http.MethodPost, "/api/v1/loops/"+id+"/cancel", nil)
	if code != http.StatusOK {
		t.Fatalf("cancel = %d %v", code, body)
	}
	if st := str(obj(body, "loop"), "status"); st != "cancelled" {
		t.Fatalf("status after cancel = %q, want cancelled (%v)", st, body)
	}
	if str(obj(body, "loop"), "finished_at") == "" {
		t.Fatalf("finished_at not set on cancel: %v", body)
	}
	// Already finished: 409. Unknown: 404.
	if code, _ := lh.do(http.MethodPost, "/api/v1/loops/"+id+"/cancel", nil); code != http.StatusConflict {
		t.Fatalf("second cancel = %d, want 409", code)
	}
	if code, _ := lh.do(http.MethodPost, "/api/v1/loops/loop_nope/cancel", nil); code != http.StatusNotFound {
		t.Fatalf("unknown cancel = %d, want 404", code)
	}
	if !loopHasEvent(lh.srv, "loop.cancelled") {
		t.Fatalf("no loop.cancelled event")
	}
	// The thread is free again: a new loop is accepted.
	if _, ok := lh.srv.loopsEngine.ActiveForThread(lh.threadID); ok {
		t.Fatalf("thread still has an active loop after cancel")
	}
}

func TestLoopHTTP_RejectInvalidAndConflict(t *testing.T) {
	release := make(chan struct{})
	lh := newLoopHarness(t, func(s *Server) loops.Hooks {
		hk := s.loopHooks()
		hk.RunCheck = func(ctx context.Context, _, _ string) (loops.CheckResult, error) {
			select {
			case <-release:
				return loops.CheckResult{Passed: true}, nil
			case <-ctx.Done():
				return loops.CheckResult{}, ctx.Err()
			}
		}
		return hk
	})
	t.Cleanup(func() { close(release) })

	cases := []struct {
		name string
		body map[string]any
	}{
		{"unknown kind", map[string]any{"kind": "forever"}},
		{"missing kind", map[string]any{}},
		{"verify without command", map[string]any{"kind": "verify-until-green"}},
		{"iterations over cap", map[string]any{"kind": "verify-until-green", "verify_command": "true", "max_iterations": 99}},
		{"negative iterations", map[string]any{"kind": "verify-until-green", "verify_command": "true", "max_iterations": -1}},
		{"wall clock over cap", map[string]any{"kind": "verify-until-green", "verify_command": "true", "max_wall_clock_sec": 99999}},
		{"negative wall clock", map[string]any{"kind": "verify-until-green", "verify_command": "true", "max_wall_clock_sec": -5}},
		{"unknown field", map[string]any{"kind": "verify-until-green", "verify_command": "true", "bogus": 1}},
	}
	for _, c := range cases {
		if code, body := lh.start(c.body); code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (%v)", c.name, code, body)
		}
	}
	// Malformed JSON body.
	if code, _ := loopReq(t, lh.client, http.MethodPost, lh.url+"/api/v1/threads/"+lh.threadID+"/loops", strings.NewReader("{not json")); code != http.StatusBadRequest {
		t.Errorf("malformed body = %d, want 400", code)
	}
	// Unknown thread.
	if code, _ := lh.do(http.MethodPost, "/api/v1/threads/th_nope/loops", map[string]any{"kind": "queue-drain"}); code != http.StatusNotFound {
		t.Errorf("unknown thread = %d, want 404", code)
	}
	// Absence of side effect: no rejected request left a row behind.
	code, list := lh.do(http.MethodGet, "/api/v1/threads/"+lh.threadID+"/loops", nil)
	if code != http.StatusOK {
		t.Fatalf("list = %d", code)
	}
	if rows, _ := list["loops"].([]any); len(rows) != 0 {
		t.Fatalf("rejected requests persisted %d rows: %v", len(rows), rows)
	}

	// Conflict: a second loop on the same thread while one is active.
	code, first := lh.start(map[string]any{"kind": "verify-until-green", "verify_command": "true"})
	if code != http.StatusCreated {
		t.Fatalf("first start = %d %v", code, first)
	}
	if code, body := lh.start(map[string]any{"kind": "verify-until-green", "verify_command": "true"}); code != http.StatusConflict {
		t.Fatalf("second start = %d, want 409 (%v)", code, body)
	}
	_, list = lh.do(http.MethodGet, "/api/v1/threads/"+lh.threadID+"/loops", nil)
	if rows, _ := list["loops"].([]any); len(rows) != 1 {
		t.Fatalf("conflicting start persisted a row: %d rows", len(rows))
	}
}

func TestLoopHTTP_ListAndGetIterations(t *testing.T) {
	gate := make(chan struct{})
	var once sync.Once
	lh := newLoopHarness(t, func(s *Server) loops.Hooks {
		hk := s.loopHooks()
		hk.RunTurn = func(ctx context.Context, threadID, _ string) (loops.TurnResult, error) {
			th, _ := s.store.GetThread(threadID)
			_ = os.WriteFile(filepath.Join(th.WorktreePath, "ok"), nil, 0o644)
			// Hold the loop after the first repair until the test releases it.
			select {
			case <-gate:
			case <-ctx.Done():
				return loops.TurnResult{}, ctx.Err()
			}
			return loops.TurnResult{Summary: "made ok"}, nil
		}
		return hk
	})
	t.Cleanup(func() { once.Do(func() { close(gate) }) })

	code, run := lh.start(map[string]any{"kind": "verify-until-green", "goal": "g", "verify_command": "test -f ok"})
	if code != http.StatusCreated {
		t.Fatalf("start = %d %v", code, run)
	}
	id := str(run, "id")

	// While active: active_loop_id is set and its iterations are inlined.
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, list := lh.do(http.MethodGet, "/api/v1/threads/"+lh.threadID+"/loops", nil)
		rows, _ := list["loops"].([]any)
		if str(list, "active_loop_id") == id && len(rows) == 1 {
			row, _ := rows[0].(map[string]any)
			if its, _ := row["iterations"].([]any); len(its) >= 1 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("active loop never showed inlined iterations: %v", list)
		}
		time.Sleep(15 * time.Millisecond)
	}
	once.Do(func() { close(gate) })
	done := lh.waitStatus(id, "completed")
	if got := strings.Join(iterPhases(done), ","); got != "verify:fail,repair:pass,verify:pass" {
		t.Fatalf("phases = %s", got)
	}

	// After finish: no active loop; iterations only with include_iterations.
	_, list := lh.do(http.MethodGet, "/api/v1/threads/"+lh.threadID+"/loops", nil)
	if str(list, "active_loop_id") != "" {
		t.Fatalf("active_loop_id = %q after finish", str(list, "active_loop_id"))
	}
	row := list["loops"].([]any)[0].(map[string]any)
	if _, has := row["iterations"]; has {
		t.Fatalf("finished loop inlined iterations without include_iterations: %v", row)
	}
	_, list = lh.do(http.MethodGet, "/api/v1/threads/"+lh.threadID+"/loops?include_iterations=true", nil)
	row = list["loops"].([]any)[0].(map[string]any)
	if its, _ := row["iterations"].([]any); len(its) != 3 {
		t.Fatalf("include_iterations returned %d iterations, want 3", len(its))
	}

	if code, _ := lh.do(http.MethodGet, "/api/v1/loops/loop_missing", nil); code != http.StatusNotFound {
		t.Fatalf("get missing = %d, want 404", code)
	}
	if code, _ := lh.do(http.MethodGet, "/api/v1/threads/th_nope/loops", nil); code != http.StatusNotFound {
		t.Fatalf("list unknown thread = %d, want 404", code)
	}
}

func TestLoopHTTP_CircuitBreakerOnIdenticalFailure(t *testing.T) {
	lh := newLoopHarness(t, func(s *Server) loops.Hooks {
		hk := s.loopHooks()
		hk.RunTurn = func(context.Context, string, string) (loops.TurnResult, error) {
			return loops.TurnResult{Summary: "noop"}, nil
		}
		return hk
	})
	_, run := lh.start(map[string]any{"kind": "verify-until-green", "verify_command": "echo boom; exit 3", "max_iterations": 5})
	done := lh.waitStatus(str(run, "id"), "failed")
	if reason := str(obj(done, "loop"), "reason"); !strings.Contains(reason, "circuit breaker") {
		t.Fatalf("reason = %q, want circuit breaker", reason)
	}
}

func TestLoopHTTP_RunCheckWorkdirAndOutputCap(t *testing.T) {
	lh := newLoopHarness(t, nil)
	res, err := lh.srv.loopRunCheck(context.Background(), lh.threadID, "pwd; head -c 200000 /dev/zero | tr '\\0' x; exit 7")
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	if res.Passed || res.ExitCode != 7 {
		t.Fatalf("result = %+v, want failed exit 7", res)
	}
	if !strings.HasPrefix(strings.TrimSpace(res.Output), lh.worktree) {
		t.Fatalf("check did not run in the worktree %q: %.80q", lh.worktree, res.Output)
	}
	if len(res.Output) > loopCheckMaxOutput+64 || !strings.Contains(res.Output, "[output truncated]") {
		t.Fatalf("output not capped: len=%d", len(res.Output))
	}
	// A cancelled loop context surfaces as an error, not a failed check.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := lh.srv.loopRunCheck(ctx, lh.threadID, "sleep 5"); err == nil {
		t.Fatal("cancelled context returned no error")
	}
}

// A loop's verify command runs agent-written code; the server's own
// HIRDFORGE_WORKBENCH_* settings (bearer token, forge token, keyring key)
// must not be in its environment, while ordinary variables still are.
func TestLoopRunCheckEnvOmitsServerSecrets(t *testing.T) {
	lh := newLoopHarness(t, nil)
	t.Setenv("HIRDFORGE_WORKBENCH_TOKEN", "server-bearer-do-not-leak")
	t.Setenv("HIRDFORGE_WORKBENCH_GITEA_TOKEN", "forge-token-do-not-leak")
	t.Setenv("WB_LOOP_ORDINARY", "visible")
	res, err := lh.srv.loopRunCheck(context.Background(), lh.threadID, "env")
	if err != nil {
		t.Fatalf("loopRunCheck: %v", err)
	}
	if strings.Contains(res.Output, "do-not-leak") || strings.Contains(res.Output, "HIRDFORGE_WORKBENCH_") {
		t.Fatalf("verify command saw server settings:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "WB_LOOP_ORDINARY=visible") {
		t.Fatalf("verify command lost its ordinary environment:\n%s", res.Output)
	}
}

func TestLoopHTTP_QueueDrainNeverLosesProbedItem(t *testing.T) {
	lh := newLoopHarness(t, nil)
	for _, txt := range []string{"first", "second"} {
		if _, err := lh.srv.store.EnqueueMessage(lh.threadID, txt, "queue"); err != nil {
			t.Fatal(err)
		}
	}
	peeks := &loopQueuePeeks{}
	for i := 0; i < 3; i++ { // repeated probes (the engine's post-budget probe) consume nothing
		item, err := lh.srv.loopNextQueueItem(lh.threadID, peeks)
		if err != nil || item == nil || item.Content != "first" {
			t.Fatalf("probe %d = %+v, %v", i, item, err)
		}
	}
	if n := len(lh.srv.store.ListQueuedMessages(lh.threadID, false)); n != 2 {
		t.Fatalf("pending after probes = %d, want 2", n)
	}
}

// --- cross-model review (review_harness / review_model) ----------------------

// reviewFake is a scripted harness: a turn whose prompt is a review prompt
// answers with the next verdict; any other turn answers "fixed". It records
// every spec so tests can see which model/harness ran which phase.
type reviewFake struct {
	id       string
	models   []string
	verdicts []string

	mu    sync.Mutex
	specs []harness.TurnSpec
	revs  int
}

func (f *reviewFake) ID() string { return f.id }
func (f *reviewFake) Probe(context.Context) (harness.Info, error) {
	return harness.Info{ID: f.id, Driver: "test"}, nil
}
func (f *reviewFake) Models(context.Context) ([]harness.ModelChoice, error) {
	var out []harness.ModelChoice
	for _, m := range f.models {
		out = append(out, harness.ModelChoice{Value: m, Name: m})
	}
	return out, nil
}
func (f *reviewFake) RunTurn(_ context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
	f.mu.Lock()
	f.specs = append(f.specs, spec)
	reply := "fixed"
	if strings.Contains(spec.Prompt, "Review the work in this worktree") {
		reply = "APPROVED"
		if f.revs < len(f.verdicts) {
			reply = f.verdicts[f.revs]
		}
		f.revs++
	}
	f.mu.Unlock()
	io.Text(reply)
	return harness.TurnResult{Final: reply}, nil
}
func (f *reviewFake) snapshot() []harness.TurnSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]harness.TurnSpec(nil), f.specs...)
}

func newCrossModelHarness(t *testing.T) (*loopHarness, *reviewFake, *reviewFake) {
	t.Helper()
	stub := newStubModel(t, 0)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
		c.Models = []string{"qwen", "qwen-review"}
		c.DefaultModel = "qwen"
	})
	primary := &reviewFake{id: harness.NativeID, verdicts: []string{"NOPE: add a nil check", "APPROVED"}}
	reviewer := &reviewFake{id: "reviewer", models: []string{"rev-1"}, verdicts: []string{"missing nil check", "NO_ISSUES"}}
	h.srv.harnesses[harness.NativeID] = primary
	h.srv.harnesses["reviewer"] = reviewer
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), nil)
	h.srv.initLoopsEngine()
	mux := http.NewServeMux()
	h.srv.registerLoopRoutes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return &loopHarness{t: t, srv: h.srv, url: ts.URL, threadID: str(th, "id"),
		worktree: str(th, "worktree_path"), client: ts.Client(), h: h}, primary, reviewer
}

func TestLoopHTTP_CrossModelReviewHarnessAndModel(t *testing.T) {
	lh, primary, reviewer := newCrossModelHarness(t)
	before, _ := lh.srv.store.GetThread(lh.threadID)

	code, run := lh.start(map[string]any{
		"kind": "implement-review-fix", "goal": "add feature", "max_iterations": 2,
		"review_harness": "reviewer", "review_model": "rev-1",
	})
	if code != http.StatusCreated {
		t.Fatalf("start = %d %v", code, run)
	}
	if str(run, "review_harness") != "reviewer" || str(run, "review_model") != "rev-1" {
		t.Fatalf("start response lost the reviewer: %v", run)
	}
	body := lh.waitStatus(str(run, "id"), "completed")
	loop := obj(body, "loop")
	if str(loop, "review_harness") != "reviewer" || str(loop, "review_model") != "rev-1" {
		t.Fatalf("GET loop lost the reviewer: %v", loop)
	}

	// Review turns ran on the reviewer harness with the review model; the
	// only fix turn ran on the thread's own harness with its own model.
	rs, ps := reviewer.snapshot(), primary.snapshot()
	if len(rs) != 2 {
		t.Fatalf("reviewer turns = %d, want 2", len(rs))
	}
	for _, sp := range rs {
		if sp.Model != "rev-1" || !strings.Contains(sp.Prompt, "Review the work in this worktree") {
			t.Fatalf("reviewer spec = model %q prompt %q", sp.Model, sp.Prompt)
		}
	}
	if len(ps) != 1 || ps[0].Model != "qwen" || !strings.Contains(ps[0].Prompt, "missing nil check") {
		t.Fatalf("primary turns = %+v, want exactly one fix turn on qwen", ps)
	}
	if len(rs[0].ResumeRef) != 0 {
		t.Fatalf("reviewer resumed a session: %q", rs[0].ResumeRef)
	}

	// The thread itself is untouched (absence of side effect).
	after, _ := lh.srv.store.GetThread(lh.threadID)
	if after.HarnessID != before.HarnessID || (after.ModelOverride == nil) != (before.ModelOverride == nil) ||
		after.HarnessSessionRef != nil {
		t.Fatalf("thread mutated: before %+v after %+v", before, after)
	}
	if len(sessionHarnessOverrideKeys()) != 0 {
		t.Fatalf("session harness override leaked: %v", sessionHarnessOverrideKeys())
	}
	// The override harness was an iteration-visible fact too.
	if !strings.Contains(strings.Join(iterPhases(body), ","), "review:pass") {
		t.Fatalf("phases = %v", iterPhases(body))
	}
}

func TestLoopHTTP_CrossModelReviewModelOnlyKeepsThreadModel(t *testing.T) {
	lh, primary, _ := newCrossModelHarness(t)
	code, run := lh.start(map[string]any{
		"kind": "implement-review-fix", "max_iterations": 2, "review_model": "qwen-review",
	})
	if code != http.StatusCreated {
		t.Fatalf("start = %d %v", code, run)
	}
	lh.waitStatus(str(run, "id"), "completed")
	var reviewModels, fixModels []string
	for _, sp := range primary.snapshot() {
		if strings.Contains(sp.Prompt, "Review the work in this worktree") {
			reviewModels = append(reviewModels, sp.Model)
		} else {
			fixModels = append(fixModels, sp.Model)
		}
	}
	if strings.Join(reviewModels, ",") != "qwen-review,qwen-review" || strings.Join(fixModels, ",") != "qwen" {
		t.Fatalf("review models = %v, fix models = %v", reviewModels, fixModels)
	}
	th, _ := lh.srv.store.GetThread(lh.threadID)
	if th.ModelOverride != nil {
		t.Fatalf("thread model_override was written: %q", *th.ModelOverride)
	}
}

func TestLoopHTTP_CrossModelReviewerRejected(t *testing.T) {
	lh, _, _ := newCrossModelHarness(t)
	for name, body := range map[string]map[string]any{
		"model on verify-until-green": {"kind": "verify-until-green", "verify_command": "true", "review_model": "qwen-review"},
		"harness on verify":           {"kind": "verify-until-green", "verify_command": "true", "review_harness": "reviewer"},
		"model on queue-drain":        {"kind": "queue-drain", "review_model": "qwen-review"},
		"unknown harness":             {"kind": "implement-review-fix", "review_harness": "nope"},
		"model not offered":           {"kind": "implement-review-fix", "review_model": "not-a-model"},
		"model not on harness":        {"kind": "implement-review-fix", "review_harness": "reviewer", "review_model": "qwen-review"},
	} {
		code, resp := lh.start(body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status = %d %v, want 400", name, code, resp)
		}
	}
	// Nothing was persisted or started by the rejected requests.
	runs, err := lh.srv.store.ListLoopRuns(lh.threadID, 0)
	if err != nil || len(runs) != 0 {
		t.Fatalf("rejected requests left runs: %+v err=%v", runs, err)
	}
}

func sessionHarnessOverrideKeys() []string {
	var out []string
	sessionHarnessOverride.Range(func(k, _ any) bool { out = append(out, k.(string)); return true })
	return out
}

func pendingTurnHarnessKeys() []pendingHarnessKey {
	var out []pendingHarnessKey
	pendingTurnHarness.Range(func(k, _ any) bool { out = append(out, k.(pendingHarnessKey)); return true })
	return out
}

func assertNoHarnessBindingsLeaked(t *testing.T, when string) {
	t.Helper()
	if k := sessionHarnessOverrideKeys(); len(k) != 0 {
		t.Fatalf("%s: session harness override leaked: %v", when, k)
	}
	if k := pendingTurnHarnessKeys(); len(k) != 0 {
		t.Fatalf("%s: pending turn harness leaked: %v", when, k)
	}
}

// failingReviewFake errors on review turns (the reviewer is unusable
// mid-loop); any other turn answers "fixed".
type failingReviewFake struct{ reviewFake }

func (f *failingReviewFake) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
	if strings.Contains(spec.Prompt, "Review the work in this worktree") {
		return harness.TurnResult{}, errors.New("reviewer exploded")
	}
	return f.reviewFake.RunTurn(ctx, spec, io)
}

// blockingReviewFake blocks a review turn until its context is cancelled.
type blockingReviewFake struct {
	reviewFake
	started chan struct{}
}

func (f *blockingReviewFake) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
	if strings.Contains(spec.Prompt, "Review the work in this worktree") {
		select {
		case f.started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return harness.TurnResult{}, ctx.Err()
	}
	return f.reviewFake.RunTurn(ctx, spec, io)
}

// P1-1: the persisted turn row records the harness the turn actually ran on;
// the thread's own harness stays unchanged.
func TestLoopHTTP_CrossModelReviewTurnRowRecordsEffectiveHarness(t *testing.T) {
	lh, _, _ := newCrossModelHarness(t)
	before, _ := lh.srv.store.GetThread(lh.threadID)
	code, run := lh.start(map[string]any{
		"kind": "implement-review-fix", "goal": "add feature", "max_iterations": 2,
		"review_harness": "reviewer", "review_model": "rev-1",
	})
	if code != http.StatusCreated {
		t.Fatalf("start = %d %v", code, run)
	}
	lh.waitStatus(str(run, "id"), "completed")

	var reviewTurns, ownTurns int
	for _, tn := range lh.srv.store.ListTurns(lh.threadID) {
		if tn.HarnessID == nil {
			t.Fatalf("turn %s has no harness_id", tn.ID)
		}
		switch tn.Model {
		case "rev-1":
			reviewTurns++
			if *tn.HarnessID != "reviewer" {
				t.Errorf("review turn %s harness_id = %q, want reviewer", tn.ID, *tn.HarnessID)
			}
		default:
			ownTurns++
			if *tn.HarnessID != harness.NativeID {
				t.Errorf("own turn %s harness_id = %q, want %s", tn.ID, *tn.HarnessID, harness.NativeID)
			}
		}
	}
	if reviewTurns != 2 || ownTurns != 1 {
		t.Fatalf("review turns = %d, own turns = %d; want 2 and 1", reviewTurns, ownTurns)
	}
	after, _ := lh.srv.store.GetThread(lh.threadID)
	if after.HarnessID != before.HarnessID {
		t.Fatalf("thread harness changed: %q -> %q", before.HarnessID, after.HarnessID)
	}
	// turn.started carries the effective harness.
	var seen []int64
	for _, e := range lh.srv.store.ListEvents() {
		if e.Kind == "turn.started" && strings.Contains(string(e.Payload), `"harness":"reviewer"`) {
			seen = append(seen, e.ID)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("turn.started events naming harness reviewer = %d, want 2", len(seen))
	}
}

// P1-3: a thread that already holds a harness session ref keeps it,
// untouched, through a cross-model review on another harness.
func TestLoopHTTP_CrossModelReviewPreservesResumeRef(t *testing.T) {
	lh, _, reviewer := newCrossModelHarness(t)
	plug := &reviewFake{id: "plug", models: []string{"plug-1"}}
	lh.srv.harnesses["plug"] = plug
	th, _ := lh.srv.store.GetThread(lh.threadID)
	ref := "resume-ref-original"
	th.HarnessID, th.HarnessSessionRef, th.AccessMode = "plug", &ref, modeUnmanaged
	if err := lh.srv.store.UpdateThread(th); err != nil {
		t.Fatal(err)
	}

	code, run := lh.start(map[string]any{
		"kind": "implement-review-fix", "max_iterations": 2,
		"review_harness": "reviewer", "review_model": "rev-1",
	})
	if code != http.StatusCreated {
		t.Fatalf("start = %d %v", code, run)
	}
	lh.waitStatus(str(run, "id"), "completed")

	for _, sp := range reviewer.snapshot() {
		if len(sp.ResumeRef) != 0 {
			t.Fatalf("reviewer resumed the thread's session: %q", sp.ResumeRef)
		}
	}
	after, _ := lh.srv.store.GetThread(lh.threadID)
	if after.HarnessID != "plug" || after.HarnessSessionRef == nil || *after.HarnessSessionRef != ref {
		t.Fatalf("thread harness/ref changed: %q %v", after.HarnessID, after.HarnessSessionRef)
	}
	assertNoHarnessBindingsLeaked(t, "after success")
}

// P1-3: the pending/session harness bindings are empty after an erroring and a
// cancelled review turn too.
func TestLoopHTTP_CrossModelReviewBindingsClearedOnErrorAndCancel(t *testing.T) {
	lh, _, _ := newCrossModelHarness(t)
	failing := &failingReviewFake{reviewFake{id: "failrev", models: []string{"f-1"}}}
	blocking := &blockingReviewFake{reviewFake: reviewFake{id: "blockrev", models: []string{"b-1"}}, started: make(chan struct{}, 1)}
	lh.srv.harnesses["failrev"] = failing
	lh.srv.harnesses["blockrev"] = blocking

	code, run := lh.start(map[string]any{
		"kind": "implement-review-fix", "max_iterations": 2,
		"review_harness": "failrev", "review_model": "f-1",
	})
	if code != http.StatusCreated {
		t.Fatalf("start = %d %v", code, run)
	}
	lh.waitStatus(str(run, "id"), "failed")
	assertNoHarnessBindingsLeaked(t, "after error")

	code, run = lh.start(map[string]any{
		"kind": "implement-review-fix", "max_iterations": 2,
		"review_harness": "blockrev", "review_model": "b-1",
	})
	if code != http.StatusCreated {
		t.Fatalf("start = %d %v", code, run)
	}
	select {
	case <-blocking.started:
	case <-time.After(10 * time.Second):
		t.Fatal("blocking reviewer never started")
	}
	if c, body := lh.do(http.MethodPost, "/api/v1/loops/"+str(run, "id")+"/cancel", nil); c != http.StatusOK {
		t.Fatalf("cancel = %d %v", c, body)
	}
	lh.waitStatus(str(run, "id"), "cancelled")
	// runSession drops its bindings on its own goroutine; give it a beat.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (len(sessionHarnessOverrideKeys()) != 0 || len(pendingTurnHarnessKeys()) != 0) {
		time.Sleep(20 * time.Millisecond)
	}
	assertNoHarnessBindingsLeaked(t, "after cancel")
}

// P2-1: an access mode a plugin reviewer harness cannot run under is a 400 at
// loop start, not a mid-loop failure.
func TestLoopHTTP_CrossModelReviewerAccessModeRejectedAtStart(t *testing.T) {
	lh, _, _ := newCrossModelHarness(t)
	lh.srv.sandboxReady = false
	th, _ := lh.srv.store.GetThread(lh.threadID)
	th.AccessMode = modeStandard
	if err := lh.srv.store.UpdateThread(th); err != nil {
		t.Fatal(err)
	}
	code, resp := lh.start(map[string]any{
		"kind": "implement-review-fix", "review_harness": "reviewer", "review_model": "rev-1",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("start = %d %v, want 400", code, resp)
	}
	if !strings.Contains(fmt.Sprint(resp), "sandbox") {
		t.Errorf("error does not name the sandbox: %v", resp)
	}
	runs, err := lh.srv.store.ListLoopRuns(lh.threadID, 0)
	if err != nil || len(runs) != 0 {
		t.Fatalf("rejected start left runs: %+v err=%v", runs, err)
	}
	// Unmanaged is allowed.
	th.AccessMode = modeUnmanaged
	if err := lh.srv.store.UpdateThread(th); err != nil {
		t.Fatal(err)
	}
	code, resp = lh.start(map[string]any{
		"kind": "implement-review-fix", "max_iterations": 2, "review_harness": "reviewer", "review_model": "rev-1",
	})
	if code != http.StatusCreated {
		t.Fatalf("unmanaged start = %d %v, want 201", code, resp)
	}
	lh.waitStatus(str(resp, "id"), "completed")
}

// TestLoopWaitIdleHonestAndBounded pins the Drill-Sergeant #4 P1: loopWaitIdle
// must (a) return ctx.Err() immediately when cancelled, and (b) never block
// past loopWaitIdleBound on an unresponsive session even with a live ctx.
func TestLoopWaitIdleHonestAndBounded(t *testing.T) {
	lh := newLoopHarness(t, nil)

	// (a) Cancel exits promptly.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	// Mark the thread busy so the waiter must actually poll.
	lh.srv.hostMu.Lock()
	lh.srv.runningByThread[lh.threadID] = "sess-pending"
	lh.srv.hostMu.Unlock()
	t.Cleanup(func() {
		lh.srv.hostMu.Lock()
		delete(lh.srv.runningByThread, lh.threadID)
		lh.srv.hostMu.Unlock()
	})
	start := time.Now()
	err := lh.srv.loopWaitIdle(ctx, lh.threadID, "sess-pending")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("cancel took %v, want prompt exit", time.Since(start))
	}

	// (b) An unresponsive session cannot pin the waiter forever: shrink the
	// bound and watch it fire with a live ctx.
	old := loopWaitIdleBound
	loopWaitIdleBound = 300 * time.Millisecond
	t.Cleanup(func() { loopWaitIdleBound = old })
	sess := "sess-stuck"
	lh.srv.hostMu.Lock()
	lh.srv.runningByThread[lh.threadID] = sess
	lh.srv.hostMu.Unlock()
	t.Cleanup(func() {
		lh.srv.hostMu.Lock()
		delete(lh.srv.runningByThread, lh.threadID)
		lh.srv.hostMu.Unlock()
	})
	start = time.Now()
	err = lh.srv.loopWaitIdle(context.Background(), lh.threadID, sess)
	if err == nil {
		t.Fatal("expected the bound to fire on an unresponsive session")
	}
	if !strings.Contains(err.Error(), "unresponsive") {
		t.Errorf("err = %v, want an unresponsive-session error", err)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Errorf("bound fired after %v — shorter than loopWaitIdleBound", time.Since(start))
	}

	// A cancelled turn mid-turn must also be reported to the engine honestly.
	lh.srv.hostMu.Lock()
	delete(lh.srv.runningByThread, lh.threadID)
	lh.srv.hostMu.Unlock()
	res, err := lh.srv.startLoopTurn(context.Background(), lh.threadID, "prompt", &loopQueuePeeks{})
	if err == nil || res.TurnID != "" {
		t.Fatalf("startLoopTurn with no live turn = %+v %v, want an error result", res, err)
	}
}

// P1-3 (Wave 3.6): when startLoopTurn claims a peeked queue item and
// startSession fails, the item is restored to pending so it is never dropped.
func TestStartLoopTurnRestoresClaimedQueueItemOnLaunchFailure(t *testing.T) {
	lh := newLoopHarness(t, nil)
	qm, err := lh.srv.store.EnqueueMessage(lh.threadID, "queued work", "queue")
	if err != nil {
		t.Fatal(err)
	}
	peeks := &loopQueuePeeks{}
	item, err := lh.srv.loopNextQueueItem(lh.threadID, peeks)
	if err != nil || item == nil || item.Content != "queued work" {
		t.Fatalf("loopNextQueueItem = %+v, %v", item, err)
	}
	// Hold the thread's running slot so startSession refuses the launch.
	lh.srv.hostMu.Lock()
	lh.srv.runningByThread[lh.threadID] = "sess-busy"
	lh.srv.hostMu.Unlock()
	t.Cleanup(func() {
		lh.srv.hostMu.Lock()
		delete(lh.srv.runningByThread, lh.threadID)
		lh.srv.hostMu.Unlock()
	})

	if _, err := lh.srv.startLoopTurn(context.Background(), lh.threadID, qm.Text, peeks); err == nil {
		t.Fatal("expected startLoopTurn to fail when running slot is busy")
	}
	got, ok := lh.srv.store.GetQueuedMessage(qm.ID)
	if !ok || got.Status != "pending" {
		t.Fatalf("queued message = %+v (ok=%v), want status=pending after launch failure", got, ok)
	}
}
