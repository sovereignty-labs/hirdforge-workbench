package main

// Tests for the Opus cross-model review of Phase 3 (loops + automations):
// recursion-guard provenance (P0-1), the four missing trigger producers
// (P1-1), graceful shutdown (P1-2), loop recovery (P1-3), the startup order
// (P1-4), atomic queue claim (P1-6), loop-vs-queue dispatch (P1-7), webhook
// hardening (P1-8), thread archive/delete vs active loops (P1-9) and
// start_loop validation (P2-1).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/automations"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/loops"
	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// --- helpers ----------------------------------------------------------------

// eventsOfKind returns the durable events of kind with decoded payloads.
func eventsOfKind(srv *Server, kind string) []map[string]any {
	var out []map[string]any
	for _, e := range srv.store.ListEvents() {
		if e.Kind != kind {
			continue
		}
		m := map[string]any{}
		_ = json.Unmarshal(e.Payload, &m)
		if e.ThreadID != nil {
			m["_thread"] = *e.ThreadID
		}
		out = append(out, m)
	}
	return out
}

// waitEvents polls the durable log until at least n events of kind exist.
func waitEvents(t *testing.T, srv *Server, kind string, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if evs := eventsOfKind(srv, kind); len(evs) >= n {
			return evs
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d %q event(s), have %d", n, kind, len(eventsOfKind(srv, kind)))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func payloadDepth(m map[string]any) int {
	n, _ := automationPayloadInt(m["automation_depth"])
	return n
}

// stubLoopHooks is a loop hook set with real persistence/event hooks and
// scripted check/turn effects.
func stubLoopHooks(srv *Server, check func(n int) (loops.CheckResult, error)) loops.Hooks {
	var calls atomic.Int32
	return loops.Hooks{
		RunCheck: func(ctx context.Context, threadID, command string) (loops.CheckResult, error) {
			return check(int(calls.Add(1)))
		},
		RunTurn: func(ctx context.Context, threadID, prompt string) (loops.TurnResult, error) {
			return loops.TurnResult{TurnID: "t", Summary: "ok"}, nil
		},
		OnIteration: srv.loopOnIteration,
		OnEvent:     srv.loopOnEvent,
	}
}

func startLoopRuleBody(trigger string) map[string]any {
	return map[string]any{
		"name": "start loop", "trigger_event": trigger, "action_kind": "start_loop",
		"action_config": map[string]any{"kind": "verify-until-green", "verify_command": "true", "max_iterations": 2},
	}
}

// --- P0-1: real provenance end to end ---------------------------------------

// An automation-started loop must stamp its OWN terminal events (no
// hand-stamped payload) so the recursion guard blocks a rule listening for
// them, and an operator-started loop must NOT be blocked (the guard is not a
// blanket).
func TestAutomationOrigin_LoopTerminalEventsAreStampedAndBlocked(t *testing.T) {
	cases := []struct {
		name    string
		trigger string
		check   func(n int) (loops.CheckResult, error)
	}{
		{"completed", "loop.completed", func(int) (loops.CheckResult, error) { return loops.CheckResult{Passed: true}, nil }},
		{"failed", "loop.failed", func(int) (loops.CheckResult, error) { return loops.CheckResult{}, errors.New("boom") }},
		{"exhausted", "loop.exhausted", func(n int) (loops.CheckResult, error) {
			return loops.CheckResult{Passed: false, ExitCode: 1, Output: fmt.Sprintf("distinct failure %d", n)}, nil
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newAutomationHarness(t)
			h.srv.loopsEngine = loops.NewEngine(stubLoopHooks(h.srv, c.check))

			// L: decision.held -> start a loop. R: the loop's terminal event
			// -> enqueue a message (must never fire for L's loop).
			loopRule := h.createRule(startLoopRuleBody("decision.held"))["id"].(string)
			reactBody := enqueueRuleBody("react to loop")
			reactBody["trigger_event"] = c.trigger
			reactRule := h.createRule(reactBody)["id"].(string)

			h.srv.dispatchAutomationEvent("decision.held", eventRefs{threadID: h.threadID}, nil)

			lr := h.waitRuns(loopRule, 1)
			if lr[0]["outcome"] != "executed" {
				t.Fatalf("start_loop rule run = %v", lr[0])
			}
			// The loop's own terminal event, stamped by the server (no test
			// stamping anywhere in this test).
			evs := waitEvents(t, h.srv, c.trigger, 1)
			ev := evs[0]
			if ev["origin_rule_id"] != loopRule || payloadDepth(ev) != 1 {
				t.Fatalf("%s payload = %v, want origin_rule_id=%s automation_depth=1", c.trigger, ev, loopRule)
			}
			rr := h.waitRuns(reactRule, 1)
			if rr[0]["outcome"] != "skipped_recursion" {
				t.Fatalf("rule on %s: outcome = %v, want skipped_recursion", c.trigger, rr[0])
			}
			if q := h.srv.store.ListQueuedMessages(h.threadID, true); len(q) != 0 {
				t.Fatalf("recursion-guarded loop event enqueued %d message(s)", len(q))
			}
			// The provenance entry is dropped once the terminal event is out.
			if n := h.srv.autoOrigins.size(originLoop); n != 0 {
				t.Fatalf("loop origin entries leaked: %d", n)
			}
		})
	}

	t.Run("operator-started loop is not blocked", func(t *testing.T) {
		h := newAutomationHarness(t)
		h.srv.loopsEngine = loops.NewEngine(stubLoopHooks(h.srv, func(int) (loops.CheckResult, error) {
			return loops.CheckResult{Passed: true}, nil
		}))
		reactBody := enqueueRuleBody("react to loop")
		reactBody["trigger_event"] = "loop.completed"
		reactRule := h.createRule(reactBody)["id"].(string)

		if _, err := h.srv.startLoopFromJSON(h.threadID, json.RawMessage(`{"kind":"verify-until-green","verify_command":"true"}`)); err != nil {
			t.Fatalf("startLoopFromJSON: %v", err)
		}
		rr := h.waitRuns(reactRule, 1)
		if rr[0]["outcome"] != "executed" {
			t.Fatalf("operator loop: rule outcome = %v, want executed", rr[0])
		}
		ev := waitEvents(t, h.srv, "loop.completed", 1)[0]
		if _, stamped := ev["origin_rule_id"]; stamped {
			t.Fatalf("operator-started loop event carries provenance: %v", ev)
		}
	})
}

// automation -> queued message -> popped session -> session/turn events: the
// provenance rides the whole chain, so a webhook rule on session.stopped
// fires for the operator's turn and is blocked for the automation's.
func TestAutomationOrigin_QueuedMessageSessionIsStamped(t *testing.T) {
	stub := newStubModel(t, 1, scriptedReply{content: "one"}, scriptedReply{content: "two"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	srv := h.srv
	proj := h.openProject(newCommittedRepo(t), nil)
	tid := str(h.createThread(str(proj, "id"), nil), "id")

	var hits atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(hook.Close)
	rule, err := srv.store.CreateAutomationRule(mustStoreRule(t, automations.Rule{
		Name: "notify on stop", Enabled: true, TriggerEvent: "session.stopped",
		ActionKind: automations.ActionWebhookNotify, ActionConfig: json.RawMessage(`{"url":"` + hook.URL + `"}`),
		CooldownSeconds: 5, MaxFiresPerHour: 10,
	}))
	if err != nil {
		t.Fatal(err)
	}

	// Operator turn 1 runs (blocked on the model); an automation enqueues a
	// follow-up behind it.
	if _, err := srv.startTurn(context.Background(), tid, "go", "", "", nil); err != nil {
		t.Fatalf("startTurn: %v", err)
	}
	waitStubBody(t, stub, 1)
	d := &automationDispatcher{s: srv}
	if err := d.EnqueueMessage(context.Background(), tid, "automation follow-up", "rule_origin", 1); err != nil {
		t.Fatalf("EnqueueMessage: %v", err)
	}
	if n := srv.autoOrigins.size(originQueue); n != 1 {
		t.Fatalf("queue origin not recorded: %d entries", n)
	}
	stub.unblock()

	// Turn 1 ends and pops the item into turn 2 (stamped); both sessions stop.
	stops := waitEvents(t, srv, "session.stopped", 2)
	var stamped, plain int
	for _, e := range stops {
		if e["origin_rule_id"] == "rule_origin" && payloadDepth(e) == 1 {
			stamped++
		} else if _, has := e["origin_rule_id"]; !has {
			plain++
		}
		if e["status"] == nil || e["reason"] != "finished" {
			t.Errorf("session.stopped payload = %v, want status + reason=finished", e)
		}
	}
	if stamped != 1 || plain != 1 {
		t.Fatalf("session.stopped stamping: stamped=%d plain=%d, want 1/1 (%v)", stamped, plain, stops)
	}
	ended := waitEvents(t, srv, "turn.ended", 2)
	var turnStamped int
	for _, e := range ended {
		if e["origin_rule_id"] == "rule_origin" && payloadDepth(e) == 1 {
			turnStamped++
		}
	}
	if turnStamped != 1 {
		t.Fatalf("turn.ended stamped count = %d, want 1 (%v)", turnStamped, ended)
	}

	// The guard in action: the operator's stop fired the webhook; the
	// automation-originated one was skipped_recursion.
	deadline := time.Now().Add(5 * time.Second)
	var runs []storepkg.AutomationRun
	for time.Now().Before(deadline) {
		if runs, _ = srv.store.ListAutomationRuns(rule.ID, 10); len(runs) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	outcomes := map[string]int{}
	for _, r := range runs {
		outcomes[r.Outcome]++
	}
	if outcomes["executed"] != 1 || outcomes["skipped_recursion"] != 1 {
		t.Fatalf("rule outcomes = %v, want 1 executed + 1 skipped_recursion", outcomes)
	}
	if hits.Load() != 1 {
		t.Fatalf("webhook hits = %d, want 1 (the stamped session must not notify)", hits.Load())
	}

	// Cleanup: nothing leaks once everything is terminal.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && (srv.autoOrigins.size(originSession) != 0 || srv.autoOrigins.size(originQueue) != 0) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.autoOrigins.size(originSession) != 0 || srv.autoOrigins.size(originQueue) != 0 {
		t.Fatalf("origin entries leaked: sessions=%d queue=%d", srv.autoOrigins.size(originSession), srv.autoOrigins.size(originQueue))
	}
}

func mustStoreRule(t *testing.T, r automations.Rule) storepkg.AutomationRule {
	t.Helper()
	sr, err := automationRuleToStore(r)
	if err != nil {
		t.Fatal(err)
	}
	return sr
}

// A cancelled automation queue item forgets its provenance.
func TestAutomationOrigin_CancelledQueueItemDropsOrigin(t *testing.T) {
	srv, _, tid := newTestServerWithThread(t)
	d := &automationDispatcher{s: srv}
	if err := d.EnqueueMessage(context.Background(), tid, "x", "rule_a", 1); err != nil {
		t.Fatal(err)
	}
	if srv.autoOrigins.size(originQueue) != 1 {
		t.Fatal("origin not recorded")
	}
	if n, err := srv.cancelPendingQueued(tid); err != nil || n != 1 {
		t.Fatalf("cancelPendingQueued = %d, %v", n, err)
	}
	if srv.autoOrigins.size(originQueue) != 0 {
		t.Fatal("cancelled item leaked its origin")
	}
}

// --- P1-1: all 8 trigger events have real producers --------------------------

func TestAutomationTriggerEvents_AllHaveRealProducers(t *testing.T) {
	produced := map[string]bool{}

	t.Run("loop.completed/failed/exhausted", func(t *testing.T) {
		for _, c := range []struct {
			kind  string
			check func(n int) (loops.CheckResult, error)
		}{
			{"loop.completed", func(int) (loops.CheckResult, error) { return loops.CheckResult{Passed: true}, nil }},
			{"loop.failed", func(int) (loops.CheckResult, error) { return loops.CheckResult{}, errors.New("boom") }},
			{"loop.exhausted", func(n int) (loops.CheckResult, error) {
				return loops.CheckResult{Output: fmt.Sprintf("fail %d", n)}, nil
			}},
		} {
			h := newAutomationHarness(t)
			h.srv.loopsEngine = loops.NewEngine(stubLoopHooks(h.srv, c.check))
			if _, err := h.srv.startLoopFromJSON(h.threadID, json.RawMessage(`{"kind":"verify-until-green","verify_command":"true","max_iterations":2}`)); err != nil {
				t.Fatalf("%s: %v", c.kind, err)
			}
			waitEvents(t, h.srv, c.kind, 1)
			produced[c.kind] = true
		}
	})

	t.Run("turn.ended+session.stopped", func(t *testing.T) {
		stub := newStubModel(t, 0, scriptedReply{content: "done"})
		h := newTestServerWith(t, func(cfg *Config) {
			cfg.InferenceURL = stub.base()
			cfg.InferenceAPIKey = "test-key"
		})
		proj := h.openProject(newCommittedRepo(t), nil)
		tid := str(h.createThread(str(proj, "id"), nil), "id")
		if _, err := h.srv.startTurn(context.Background(), tid, "go", "", "", nil); err != nil {
			t.Fatal(err)
		}
		waitEvents(t, h.srv, "turn.ended", 1)
		stop := waitEvents(t, h.srv, "session.stopped", 1)[0]
		if stop["status"] != "finished" || stop["reason"] != "finished" || stop["_thread"] != tid {
			t.Fatalf("session.stopped = %v", stop)
		}
		produced["turn.ended"], produced["session.stopped"] = true, true
	})

	t.Run("decision.held", func(t *testing.T) {
		stub := heldStub(t, "exec", `{"command":"git push origin main"}`, "done")
		h := newTestServerWith(t, func(cfg *Config) {
			cfg.InferenceURL = stub.base()
			cfg.InferenceAPIKey = "test-key"
		})
		proj := h.openProject(newCommittedRepo(t), nil)
		tid := str(h.createThread(str(proj, "id"), nil), "id")
		if _, err := h.srv.startTurn(context.Background(), tid, "push it", "", "", nil); err != nil {
			t.Fatal(err)
		}
		held := waitEvents(t, h.srv, "decision.held", 1)[0]
		queue := h.srv.decisions.list(tid)
		if len(queue) != 1 || held["decision_id"] != queue[0].ID || held["tool"] != "exec" || held["_thread"] != tid {
			t.Fatalf("decision.held = %v, queue = %+v", held, queue)
		}
		if _, err := h.srv.decisions.decide(tid, queue[0].ID, decisionReject, "test over", nil); err != nil {
			t.Fatal(err)
		}
		produced["decision.held"] = true
	})

	t.Run("pr.check_failed+pr.checks_green", func(t *testing.T) {
		h := newAutomationHarness(t)
		now := time.Date(2026, 11, 21, 5, 0, 0, 0, time.UTC)
		var clk sync.Mutex
		h.srv.prMonitorMu.Lock()
		h.srv.prCfgOverride = prMonitorConfig{pollInterval: 30 * time.Second, wakeCooldown: -1, nowFn: func() time.Time {
			clk.Lock()
			defer clk.Unlock()
			return now
		}}
		h.srv.prMonitorMu.Unlock()
		advance := func() { clk.Lock(); now = now.Add(31 * time.Second); clk.Unlock() }

		url := "https://git.example.com/acme/workbench/pulls/18"
		snap := func(sha, ci string) scmspkg.PullSnapshot {
			return scmspkg.PullSnapshot{
				Number: 18, WebURL: url, State: "open", Mergeable: boolPtrT(true),
				HeadRef: "feat/x", HeadSHA: sha, BaseRef: "main", CIState: ci,
				Checks: []scmspkg.CheckStatus{{Context: "ci / build", Status: ci}},
			}
		}
		forge := &scriptedForge{cred: true, snap: snap("aaa111", "pending")}
		h.srv.forge = forge

		// Rules fed by the real producers: failure -> enqueue; green -> enqueue.
		failBody := enqueueRuleBody("fix {{branch}}")
		failBody["trigger_event"] = "pr.check_failed"
		failBody["filter"] = map[string]any{"state": "failure", "branch_glob": "feat/*"}
		failRule := h.createRule(failBody)["id"].(string)
		greenBody := enqueueRuleBody("green {{branch}}")
		greenBody["trigger_event"] = "pr.checks_green"
		greenRule := h.createRule(greenBody)["id"].(string)

		if _, _, _, err := h.srv.watchPullRequest(context.Background(), h.threadID, url); err != nil {
			t.Fatalf("watchPullRequest: %v", err)
		}
		// Baseline poll (unchanged snapshot) emits nothing.
		advance()
		h.srv.pollDuePRsOnce(context.Background())
		if len(eventsOfKind(h.srv, "pr.check_failed"))+len(eventsOfKind(h.srv, "pr.checks_green")) != 0 {
			t.Fatal("unchanged baseline emitted a PR check event")
		}

		forge.setSnapshot(snap("aaa111", "failure"), nil)
		advance()
		h.srv.pollDuePRsOnce(context.Background())
		failed := waitEvents(t, h.srv, "pr.check_failed", 1)[0]
		if failed["state"] != "failure" || failed["branch"] != "feat/x" || failed["_thread"] != h.threadID || failed["number"] != float64(18) {
			t.Fatalf("pr.check_failed = %v", failed)
		}
		if r := h.waitRuns(failRule, 1); r[0]["outcome"] != "executed" {
			t.Fatalf("pr.check_failed rule outcome = %v", r[0])
		}

		// The fix lands (new head, CI green).
		forge.setSnapshot(snap("bbb222", "success"), nil)
		advance()
		h.srv.pollDuePRsOnce(context.Background())
		green := waitEvents(t, h.srv, "pr.checks_green", 1)[0]
		if green["state"] != "success" || green["_thread"] != h.threadID {
			t.Fatalf("pr.checks_green = %v", green)
		}
		if r := h.waitRuns(greenRule, 1); r[0]["outcome"] != "executed" {
			t.Fatalf("pr.checks_green rule outcome = %v", r[0])
		}
		if n := len(eventsOfKind(h.srv, "pr.check_failed")); n != 1 {
			t.Fatalf("pr.check_failed emitted %d times, want exactly once", n)
		}
		produced["pr.check_failed"], produced["pr.checks_green"] = true, true
	})

	// Every trigger the engine accepts must have been driven above: adding a
	// trigger without a real producer (and a case here) fails this test.
	for _, k := range automations.ValidTriggerEvents {
		if !produced[k] {
			t.Errorf("trigger %q has no real producer exercised in cmd/workbench-server", k)
		}
	}
}

// --- P1-2 / P1-4: shutdown + startup order -----------------------------------

func TestAutomationShutdown_DrainsLoopsAndDispatchesBeforeStoreCloses(t *testing.T) {
	srv, _, tid := newTestServerWithThread(t)
	entered := make(chan struct{})
	var enteredOnce sync.Once
	hooks := loops.Hooks{
		RunCheck: func(ctx context.Context, threadID, command string) (loops.CheckResult, error) {
			enteredOnce.Do(func() { close(entered) })
			<-ctx.Done() // a loop mid-verify: only cancellation ends it
			return loops.CheckResult{}, ctx.Err()
		},
		RunTurn:     func(context.Context, string, string) (loops.TurnResult, error) { return loops.TurnResult{}, nil },
		OnIteration: srv.loopOnIteration,
		OnEvent:     srv.loopOnEvent,
	}
	srv.loopsEngine = loops.NewEngine(hooks)
	run, err := srv.startLoopFromJSON(tid, json.RawMessage(`{"kind":"verify-until-green","verify_command":"true"}`))
	if err != nil {
		t.Fatal(err)
	}
	// Wait deterministically for the loop to reach its blocking check.
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not reach blocking check")
	}

	// An automation dispatch in flight while shutting down.
	srv.dispatchAutomationEvent("turn.ended", eventRefs{threadID: tid}, nil)

	closeErr := make(chan error, 1)
	go func() { closeErr <- srv.Close() }()
	select {
	case err := <-closeErr:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	// The loop was cancelled and its terminal row written BEFORE the store
	// closed: re-open the DB file and read it.
	st, err := storepkg.New(srv.dataDir + "/state.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got, err := st.GetLoopRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != loops.StatusCancelled || got.FinishedAt == nil {
		t.Fatalf("loop row after Close = %+v, want cancelled with finished_at", got)
	}
	// Post-close dispatches are no-ops (no panic, no goroutine leak into a
	// closed store).
	srv.dispatchAutomationEvent("turn.ended", eventRefs{threadID: tid}, nil)
}

// The engines must exist before NewServer starts any background goroutine
// that can emit events (P1-4): s.event from the PR monitor / sweepers /
// scheduler reads them. The ordering is pinned structurally (a race between
// init and the first emitted event is timing-dependent, so a behavioural test
// would be flaky): in NewServer, both init calls precede every start* call.
func TestLoopServerStartup_EnginesInitializedBeforeBackgroundWork(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "server.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	order := map[string]int{}
	n := 0
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "NewServer" {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "s" {
					n++
					if _, seen := order[sel.Sel.Name]; !seen {
						order[sel.Sel.Name] = n
					}
				}
			}
			return true
		})
	}
	inits := []string{"initLoopsEngine", "initAutomationsEngine"}
	starts := []string{"startChildTaskSweeper", "startPRMonitor", "startSecretRefSweeper", "startScheduler"}
	for _, name := range append(append([]string{}, inits...), starts...) {
		if order[name] == 0 {
			t.Fatalf("NewServer does not call s.%s", name)
		}
	}
	for _, i := range inits {
		for _, st := range starts {
			if order[i] > order[st] {
				t.Errorf("s.%s (call #%d) must precede s.%s (call #%d): the engines must exist before any background goroutine can emit events", i, order[i], st, order[st])
			}
		}
	}

	// And the behavioural half: a booted server has both engines.
	srv, _, _ := newTestServerWithThread(t)
	if srv.loopsEngine == nil || srv.automationsEngine == nil {
		t.Fatalf("engines not initialized by NewServer: loops=%v automations=%v", srv.loopsEngine != nil, srv.automationsEngine != nil)
	}
}

// --- P1-3: crash recovery of orphaned loop runs --------------------------------

func TestRecoveryLoopRuns_StaleRunningRowsAreFailedAtStartup(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	tid := str(h.createThread(str(proj, "id"), nil), "id")
	stale, err := h.srv.store.CreateLoopRun(storepkg.LoopRun{ThreadID: tid, Kind: "verify-until-green", Status: "running", VerifyCommand: "true", MaxIterations: 3})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := h.srv.store.CreateLoopRun(storepkg.LoopRun{ThreadID: tid, Kind: "queue-drain", MaxIterations: 3}) // pending by default
	if err != nil {
		t.Fatal(err)
	}
	done, err := h.srv.store.CreateLoopRun(storepkg.LoopRun{ThreadID: tid, Kind: "queue-drain", Status: "completed", MaxIterations: 3})
	if err != nil {
		t.Fatal(err)
	}

	// Restart over the same data dir: recover() runs at boot.
	h.srv.Close()
	h2 := newTestServerWithDir(t, h.dataDir)

	for _, id := range []string{stale.ID, pending.ID} {
		got, err := h2.srv.store.GetLoopRun(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != loops.StatusFailed || got.Reason != loopInterruptedReason || got.FinishedAt == nil {
			t.Fatalf("loop %s after restart = %+v, want failed/%q/finished_at set", id, got, loopInterruptedReason)
		}
	}
	got, _ := h2.srv.store.GetLoopRun(done.ID)
	if got.Status != "completed" || got.Reason != "" {
		t.Fatalf("terminal loop was touched: %+v", got)
	}
	evs := eventsOfKind(h2.srv, "persist.recovery.loop_interrupted")
	if len(evs) != 2 {
		t.Fatalf("loop_interrupted events = %v, want 2 (one per orphan)", evs)
	}
	seen := map[string]bool{}
	for _, e := range evs {
		seen[fmt.Sprint(e["loop_id"])] = true
		if e["_thread"] != tid {
			t.Errorf("event thread = %v, want %s", e["_thread"], tid)
		}
	}
	if !seen[stale.ID] || !seen[pending.ID] {
		t.Fatalf("events missing orphan ids: %v", seen)
	}
}

// --- P1-6 / P1-7: queue claim + loop dispatch ---------------------------------

// queue-drain claims the peeked item BY ID: a cancelled item is an explicit
// error, and a different pending item is never popped in its place.
func TestLoopQueueDrain_ClaimByID_CancelledItemIsExplicitError(t *testing.T) {
	lh := newLoopHarness(t, nil)
	srv := lh.srv
	first, _ := srv.store.EnqueueMessage(lh.threadID, "first", "queue")
	second, _ := srv.store.EnqueueMessage(lh.threadID, "second", "queue")

	peeks := &loopQueuePeeks{}
	item, err := srv.loopNextQueueItem(lh.threadID, peeks)
	if err != nil || item == nil || item.ID != first.ID {
		t.Fatalf("peek = %+v, %v", item, err)
	}
	// The operator cancels the peeked item before the loop runs it.
	if _, err := srv.store.CancelQueuedMessage(lh.threadID, first.ID); err != nil {
		t.Fatal(err)
	}
	_, err = srv.loopRunTurn(context.Background(), lh.threadID, "first", peeks)
	if err == nil || !strings.Contains(err.Error(), "no longer pending") {
		t.Fatalf("loopRunTurn err = %v, want explicit no-longer-pending error", err)
	}
	// The other item was NOT popped in its place, and no session started.
	if got, ok := srv.store.GetQueuedMessage(second.ID); !ok || got.Status != storepkg.QueueStatusPending {
		t.Fatalf("second item = %+v, ok=%v; must still be pending", got, ok)
	}
	if n := len(srv.store.ListSessions(lh.threadID)); n != 0 {
		t.Fatalf("a session started for a cancelled item (%d sessions)", n)
	}
	if len(eventsOfKind(srv, "loop.queue_claim_lost")) != 1 {
		t.Fatal("lost claim was not announced in the event log")
	}
}

// Any active loop (not just queue-drain) suppresses the automatic queued
// follow-up at session end.
func TestLoopActive_SuppressesAutoQueuedFollowUp(t *testing.T) {
	for _, kind := range []string{loops.KindVerifyUntilGreen, loops.KindImplementReviewFix, loops.KindQueueDrain} {
		t.Run(kind, func(t *testing.T) {
			stub := newStubModel(t, 1, scriptedReply{content: "one"}, scriptedReply{content: "two"})
			h := newTestServerWith(t, func(cfg *Config) {
				cfg.InferenceURL = stub.base()
				cfg.InferenceAPIKey = "test-key"
			})
			srv := h.srv
			proj := h.openProject(newCommittedRepo(t), nil)
			tid := str(h.createThread(str(proj, "id"), nil), "id")

			// A loop that stays active until released, with no-op hooks.
			stop := make(chan struct{})
			srv.loopsEngine = loops.NewEngine(loops.Hooks{
				RunCheck: func(ctx context.Context, _, _ string) (loops.CheckResult, error) {
					<-stop
					return loops.CheckResult{Passed: true}, nil
				},
				RunTurn: func(ctx context.Context, _, _ string) (loops.TurnResult, error) {
					<-stop
					return loops.TurnResult{}, nil
				},
				RunReview: func(ctx context.Context, _, _, _ string) (loops.ReviewResult, error) {
					<-stop
					return loops.ReviewResult{Approved: true}, nil
				},
				NextQueueItem: func(ctx context.Context, _ string) (*loops.QueueItem, error) { <-stop; return nil, nil },
			})
			t.Cleanup(func() { close(stop) })
			spec := loops.NewSpec(tid, kind)
			spec.VerifyCommand = "true"
			if _, err := srv.loopsEngine.Start(context.Background(), spec); err != nil {
				t.Fatal(err)
			}

			if _, err := srv.startTurn(context.Background(), tid, "go", "", "", nil); err != nil {
				t.Fatal(err)
			}
			waitStubBody(t, stub, 1)
			if _, err := srv.store.EnqueueMessage(tid, "queued behind", "queue"); err != nil {
				t.Fatal(err)
			}
			stub.unblock()
			waitEvents(t, srv, "session.stopped", 1)
			time.Sleep(150 * time.Millisecond) // a (wrong) auto-pop would have started a session by now
			if n := len(srv.store.ListSessions(tid)); n != 1 {
				t.Fatalf("%s loop active: %d sessions, want 1 (no automatic follow-up)", kind, n)
			}
			if n := srv.store.CountPendingQueuedMessages(tid); n != 1 {
				t.Fatalf("pending queue = %d, want the item untouched", n)
			}
		})
	}
}

// --- P1-8: webhook hardening ----------------------------------------------------

func TestAutomationWebhook_NeverFollowsRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetHits.Add(1) }))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect) // 307 would replay the POST body
	}))
	t.Cleanup(redirector.Close)

	srv, _, _ := newTestServerWithThread(t)
	d := &automationDispatcher{s: srv}
	err := d.SendWebhook(context.Background(), redirector.URL, automations.Event{Kind: "turn.ended"}, automations.Rule{ID: "r"})
	if err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("redirecting webhook err = %v, want a loud non-2xx failure", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("webhook followed a redirect to a host the rule never named (%d hits)", targetHits.Load())
	}
}

func TestAutomationHTTP_WebhookSecretRefRejected(t *testing.T) {
	h := newAutomationHarness(t)
	code, obj := h.do("POST", "/api/v1/automations", map[string]any{
		"name": "signed", "trigger_event": "turn.ended", "action_kind": "webhook_notify",
		"action_config": map[string]any{"url": "https://example.com/h", "secret_ref": "sref_1"},
	})
	if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(obj), "secret_ref signing is not yet supported") {
		t.Fatalf("secret_ref create = %d %v, want 400 naming the unsupported signing", code, obj)
	}
}

// --- P1-9: archive/delete cancel an active loop -----------------------------------

func TestThread_ArchiveAndDeleteCancelAndWaitActiveLoop(t *testing.T) {
	for _, op := range []string{"archive", "delete"} {
		t.Run(op, func(t *testing.T) {
			lh := newLoopHarness(t, func(s *Server) loops.Hooks {
				return loops.Hooks{
					RunCheck: func(ctx context.Context, _, _ string) (loops.CheckResult, error) {
						<-ctx.Done()
						return loops.CheckResult{}, ctx.Err()
					},
					RunTurn:     func(context.Context, string, string) (loops.TurnResult, error) { return loops.TurnResult{}, nil },
					OnIteration: s.loopOnIteration,
					OnEvent:     s.loopOnEvent,
				}
			})
			code, body := lh.start(map[string]any{"kind": "verify-until-green", "verify_command": "true"})
			if code != http.StatusCreated {
				t.Fatalf("start: %d %v", code, body)
			}
			loopID := str(body, "id")
			if _, ok := lh.srv.loopsEngine.ActiveForThread(lh.threadID); !ok {
				t.Fatal("loop not active")
			}

			var status int
			if op == "archive" {
				status, _ = lh.h.reqJSON(http.MethodPost, "/api/v1/threads/"+lh.threadID+"/archive", nil)
			} else {
				status, _ = lh.h.reqJSON(http.MethodDelete, "/api/v1/threads/"+lh.threadID, nil)
			}
			if status != http.StatusOK && status != http.StatusNoContent {
				t.Fatalf("%s thread with an active loop = %d, want success", op, status)
			}
			if _, ok := lh.srv.loopsEngine.ActiveForThread(lh.threadID); ok {
				t.Fatal("loop still active after thread " + op)
			}
			if st, ok := lh.srv.loopsEngine.Get(loopID); !ok || st.Status != loops.StatusCancelled {
				t.Fatalf("loop state after %s = %+v ok=%v, want cancelled", op, st, ok)
			}
			if len(eventsOfKind(lh.srv, "loop.cancelled")) != 1 {
				t.Fatal("loop.cancelled not emitted")
			}
		})
	}
}

// --- P2-1: start_loop config validated at save time -----------------------------------

func TestAutomationHTTP_StartLoopMaxIterationsValidatedAtSave(t *testing.T) {
	h := newAutomationHarness(t)
	body := func(kind string, iters int) map[string]any {
		cfg := map[string]any{"kind": kind, "max_iterations": iters}
		if kind == "verify-until-green" {
			cfg["verify_command"] = "go test ./..."
		}
		return map[string]any{"name": "l", "trigger_event": "loop.failed", "action_kind": "start_loop", "action_config": cfg}
	}
	// 11 passes the rule engine's own 0..50 bound but exceeds verify's cap of 10.
	for _, c := range []struct {
		kind  string
		iters int
	}{{"verify-until-green", 11}, {"implement-review-fix", 7}, {"queue-drain", 21}} {
		code, obj := h.do("POST", "/api/v1/automations", body(c.kind, c.iters))
		if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(obj), "max_iterations") {
			t.Errorf("%s/%d create = %d %v, want 400 naming max_iterations", c.kind, c.iters, code, obj)
		}
	}
	// At the cap it saves and fires.
	ok := h.createRule(body("verify-until-green", 10))
	id := ok["id"].(string)

	// PATCH validates the same way.
	code, obj := h.do("PATCH", "/api/v1/automations/"+id, map[string]any{
		"action_config": map[string]any{"kind": "verify-until-green", "verify_command": "true", "max_iterations": 11},
	})
	if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(obj), "max_iterations") {
		t.Fatalf("PATCH over-cap = %d %v, want 400", code, obj)
	}
}
