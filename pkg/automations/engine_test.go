package automations

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type call struct {
	kind, thread, prompt, origin string
	depth                        int
	cfg                          json.RawMessage
	url                          string
}

type fakeDispatcher struct {
	mu    sync.Mutex
	calls []call
	err   error
	block bool
	panic bool
}

func (d *fakeDispatcher) record(c call) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, c)
	return d.err
}
func (d *fakeDispatcher) count() int { d.mu.Lock(); defer d.mu.Unlock(); return len(d.calls) }

func (d *fakeDispatcher) EnqueueMessage(ctx context.Context, thread, prompt, origin string, depth int) error {
	if d.panic {
		panic("boom")
	}
	if d.block {
		<-ctx.Done()
		return ctx.Err()
	}
	return d.record(call{kind: ActionEnqueueMessage, thread: thread, prompt: prompt, origin: origin, depth: depth})
}
func (d *fakeDispatcher) StartLoop(_ context.Context, thread string, cfg json.RawMessage, origin string, depth int) error {
	return d.record(call{kind: ActionStartLoop, thread: thread, cfg: cfg, origin: origin, depth: depth})
}
func (d *fakeDispatcher) SendWebhook(_ context.Context, url string, ev Event, r Rule) error {
	return d.record(call{kind: ActionWebhookNotify, url: url, thread: ev.ThreadID, origin: r.ID})
}

type harness struct {
	eng   *Engine
	disp  *fakeDispatcher
	clock *fakeClock
	recs  *[]RunRecord
}

func newHarness(t *testing.T, rules ...Rule) harness {
	t.Helper()
	clock := &fakeClock{t: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)}
	disp := &fakeDispatcher{}
	var mu sync.Mutex
	recs := []RunRecord{}
	eng := NewEngine(EngineConfig{
		Rules:      func() ([]Rule, error) { return rules, nil },
		Dispatcher: disp,
		Recorder:   func(r RunRecord) { mu.Lock(); recs = append(recs, r); mu.Unlock() },
		Now:        clock.Now,
	})
	return harness{eng, disp, clock, &recs}
}

func enqueueRule(id string) Rule {
	return Rule{
		ID: id, Name: id, Enabled: true, TriggerEvent: TriggerTurnEnded,
		ActionKind:   ActionEnqueueMessage,
		ActionConfig: json.RawMessage(`{"prompt":"continue {{thread_id}} on {{branch}}","target_thread":"same"}`),
	}
}

func turnEnded(thread string) Event {
	return Event{Kind: TriggerTurnEnded, ProjectID: "p1", ThreadID: thread, Payload: map[string]any{"branch": "wb/x"}}
}

func TestAutomationValidateRule(t *testing.T) {
	e := NewEngine(EngineConfig{})
	ok := func(r Rule) Rule {
		t.Helper()
		if err := e.ValidateRule(&r); err != nil {
			t.Fatalf("ValidateRule(%+v): %v", r, err)
		}
		return r
	}
	bad := func(name string, r Rule, want string) {
		t.Helper()
		err := e.ValidateRule(&r)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err = %v, want containing %q", name, err, want)
		}
	}

	base := enqueueRule("r")
	got := ok(base)
	if got.CooldownSeconds != 30 || got.MaxFiresPerHour != 10 {
		t.Fatalf("defaults = %d/%d", got.CooldownSeconds, got.MaxFiresPerHour)
	}
	c := base
	c.CooldownSeconds, c.MaxFiresPerHour = 1, 1000
	if got := ok(c); got.CooldownSeconds != 5 || got.MaxFiresPerHour != 60 {
		t.Fatalf("clamped = %d/%d", got.CooldownSeconds, got.MaxFiresPerHour)
	}

	n := base
	n.Name = "  "
	bad("name", n, "name")
	tr := base
	tr.TriggerEvent = "nope"
	bad("trigger", tr, "trigger_event")
	ak := base
	ak.ActionKind = "nope"
	bad("action", ak, "action_kind")
	np := base
	np.ActionConfig = json.RawMessage(`{"prompt":""}`)
	bad("empty prompt", np, "prompt")
	nc := base
	nc.ActionConfig = nil
	bad("nil config", nc, "action_config")
	uf := base
	uf.ActionConfig = json.RawMessage(`{"prompt":"x","surprise":1}`)
	bad("unknown field", uf, "invalid action_config")
	gl := base
	gl.Filter.BranchGlob = "[bad"
	bad("glob", gl, "branch_glob")

	loop := Rule{Name: "l", TriggerEvent: TriggerLoopFailed, ActionKind: ActionStartLoop}
	loop.ActionConfig = json.RawMessage(`{"kind":"verify-until-green","verify_command":"go test ./...","max_iterations":3}`)
	ok(loop)
	loop.ActionConfig = json.RawMessage(`{"kind":"verify-until-green"}`)
	bad("verify cmd", loop, "verify_command")
	loop.ActionConfig = json.RawMessage(`{"kind":"bogus"}`)
	bad("loop kind", loop, "kind")
	loop.ActionConfig = json.RawMessage(`{"kind":"queue-drain","max_iterations":999}`)
	bad("iterations", loop, "max_iterations")

	wh := Rule{Name: "w", TriggerEvent: TriggerPRChecksGreen, ActionKind: ActionWebhookNotify}
	wh.ActionConfig = json.RawMessage(`{"url":"https://example.com/hook"}`)
	ok(wh)
	// P1-8: secret_ref signing is not implemented, so it must be rejected
	// loudly rather than silently ignored (an operator would believe the
	// deliveries are signed).
	wh.ActionConfig = json.RawMessage(`{"url":"https://example.com/hook","secret_ref":"k"}`)
	bad("webhook secret_ref", wh, "secret_ref signing is not yet supported")
	wh.ActionConfig = json.RawMessage(`{"url":"ftp://example.com"}`)
	bad("webhook scheme", wh, "http(s)")
	wh.ActionConfig = json.RawMessage(`{"url":"file:///etc/passwd"}`)
	bad("webhook file", wh, "http(s)")
}

func TestAutomationEnumHelpers(t *testing.T) {
	for _, s := range ValidTriggerEvents {
		if !IsValidTriggerEvent(s) {
			t.Fatalf("%s should be valid", s)
		}
	}
	if len(ValidTriggerEvents) != 8 || IsValidTriggerEvent("turn.started") {
		t.Fatal("trigger set wrong")
	}
	if len(ValidActionKinds) != 3 || !IsValidActionKind(ActionStartLoop) || IsValidActionKind("rm") {
		t.Fatal("action set wrong")
	}
}

func TestAutomationMatches(t *testing.T) {
	e := NewEngine(EngineConfig{})
	three := 3
	base := enqueueRule("r")
	ev := Event{Kind: TriggerTurnEnded, ProjectID: "p1", Payload: map[string]any{
		"state": "error", "branch": "wb/fix-1", "summary": "Build FAILED badly", "exit_code": float64(7),
	}}
	cases := []struct {
		name string
		mut  func(r *Rule, ev *Event)
		want bool
	}{
		{"plain", func(*Rule, *Event) {}, true},
		{"disabled", func(r *Rule, _ *Event) { r.Enabled = false }, false},
		{"wrong trigger", func(r *Rule, _ *Event) { r.TriggerEvent = TriggerPRCheckFailed }, false},
		{"project match", func(r *Rule, _ *Event) { r.ProjectID = "p1" }, true},
		{"project mismatch", func(r *Rule, _ *Event) { r.ProjectID = "p2" }, false},
		{"state match", func(r *Rule, _ *Event) { r.Filter.State = "error" }, true},
		{"state mismatch", func(r *Rule, _ *Event) { r.Filter.State = "stopped" }, false},
		{"glob match", func(r *Rule, _ *Event) { r.Filter.BranchGlob = "wb/*" }, true},
		{"glob mismatch", func(r *Rule, _ *Event) { r.Filter.BranchGlob = "main" }, false},
		{"glob no branch", func(r *Rule, e *Event) { r.Filter.BranchGlob = "*"; delete(e.Payload, "branch") }, false},
		{"glob invalid", func(r *Rule, _ *Event) { r.Filter.BranchGlob = "[" }, false},
		{"contains ci", func(r *Rule, _ *Event) { r.Filter.Contains = "build failed" }, true},
		{"contains miss", func(r *Rule, _ *Event) { r.Filter.Contains = "timeout" }, false},
		{"contains error field", func(r *Rule, e *Event) { r.Filter.Contains = "oom"; e.Payload["error"] = "OOM killed" }, true},
		{"exit ok", func(r *Rule, _ *Event) { r.Filter.MinExitCode = &three }, true},
		{"exit too low", func(r *Rule, e *Event) { r.Filter.MinExitCode = &three; e.Payload["exit_code"] = 2 }, false},
		{"exit absent", func(r *Rule, e *Event) { r.Filter.MinExitCode = &three; delete(e.Payload, "exit_code") }, false},
		{"exit int64", func(r *Rule, e *Event) { r.Filter.MinExitCode = &three; e.Payload["exit_code"] = int64(3) }, true},
		{"exit json.Number", func(r *Rule, e *Event) { r.Filter.MinExitCode = &three; e.Payload["exit_code"] = json.Number("9") }, true},
	}
	for _, tc := range cases {
		r, evc := base, ev
		evc.Payload = map[string]any{}
		for k, v := range ev.Payload {
			evc.Payload[k] = v
		}
		tc.mut(&r, &evc)
		if got := e.Matches(r, evc); got != tc.want {
			t.Errorf("%s: Matches = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAutomationRenderPromptTemplate(t *testing.T) {
	ev := Event{Kind: "pr.check_failed", ProjectID: "p1", ThreadID: "t1",
		Payload: map[string]any{"branch": "wb/a", "error": "bad {{thread_id}}", "summary": strings.Repeat("x", 5000)}}
	got := RenderPromptTemplate("{{thread_id}}|{{ project_id }}|{{event_kind}}|{{branch}}|{{error}}|{{unknown}}", ev)
	if got != "t1|p1|pr.check_failed|wb/a|bad {{thread_id}}|{{unknown}}" {
		t.Fatalf("render = %q (values must not be re-expanded, unknowns untouched)", got)
	}
	if s := RenderPromptTemplate("{{summary}}", ev); len([]rune(s)) != maxTemplateValueRunes+1 {
		t.Fatalf("summary not bounded: %d runes", len([]rune(s)))
	}
	if RenderPromptTemplate("{{branch}}", Event{}) != "" {
		t.Fatal("missing payload should render empty")
	}
}

func TestAutomationHandleEventExecutes(t *testing.T) {
	h := newHarness(t, enqueueRule("r1"))
	recs := h.eng.HandleEvent(context.Background(), turnEnded("t1"))
	if len(recs) != 1 || recs[0].Outcome != OutcomeExecuted || recs[0].RuleID != "r1" || recs[0].ThreadID != "t1" {
		t.Fatalf("recs = %+v", recs)
	}
	if len(*h.recs) != 1 {
		t.Fatalf("recorder got %d records", len(*h.recs))
	}
	if h.disp.count() != 1 {
		t.Fatalf("dispatch calls = %d", h.disp.count())
	}
	c := h.disp.calls[0]
	if c.thread != "t1" || c.prompt != "continue t1 on wb/x" || c.origin != "r1" || c.depth != 1 {
		t.Fatalf("call = %+v", c)
	}
}

func TestAutomationNoMatchNoRecordNoDispatch(t *testing.T) {
	h := newHarness(t, enqueueRule("r1"))
	recs := h.eng.HandleEvent(context.Background(), Event{Kind: TriggerSessionStopped, ThreadID: "t1"})
	if len(recs) != 0 || len(*h.recs) != 0 || h.disp.count() != 0 {
		t.Fatalf("non-matching event had effects: %+v", recs)
	}
}

func TestAutomationRecursionGuard(t *testing.T) {
	h := newHarness(t, enqueueRule("r1"), enqueueRule("r2"))

	ev := turnEnded("t1")
	ev.AutomationDepth = 1
	ev.OriginRuleID = "r1"
	recs := h.eng.HandleEvent(context.Background(), ev)
	if len(recs) != 2 {
		t.Fatalf("recs = %+v", recs)
	}
	for _, r := range recs {
		if r.Outcome != OutcomeSkippedRecursion {
			t.Fatalf("outcome = %s, want skipped_recursion", r.Outcome)
		}
	}

	// Self-origin at depth 0 is also skipped for that rule only.
	ev2 := turnEnded("t2")
	ev2.OriginRuleID = "r1"
	recs = h.eng.HandleEvent(context.Background(), ev2)
	byRule := map[string]string{}
	for _, r := range recs {
		byRule[r.RuleID] = r.Outcome
	}
	if byRule["r1"] != OutcomeSkippedRecursion || byRule["r2"] != OutcomeExecuted {
		t.Fatalf("byRule = %v", byRule)
	}
	// Absence of side effect: only r2's single legit dispatch happened, and
	// skipped runs did not consume cooldown/rate budget.
	if h.disp.count() != 1 {
		t.Fatalf("dispatch calls = %d, want 1", h.disp.count())
	}
	if recs := h.eng.HandleEvent(context.Background(), turnEnded("t1")); recs[0].Outcome != OutcomeExecuted {
		t.Fatalf("recursion skip consumed budget: %+v", recs)
	}
}

func TestAutomationCooldownPerRuleThread(t *testing.T) {
	r := enqueueRule("r1")
	r.CooldownSeconds = 30
	h := newHarness(t, r)
	ctx := context.Background()

	if o := h.eng.HandleEvent(ctx, turnEnded("t1"))[0].Outcome; o != OutcomeExecuted {
		t.Fatalf("first = %s", o)
	}
	if o := h.eng.HandleEvent(ctx, turnEnded("t1"))[0].Outcome; o != OutcomeSkippedCooldown {
		t.Fatalf("second = %s", o)
	}
	// A different thread has its own cooldown.
	if o := h.eng.HandleEvent(ctx, turnEnded("t2"))[0].Outcome; o != OutcomeExecuted {
		t.Fatalf("other thread = %s", o)
	}
	h.clock.Advance(29 * time.Second)
	if o := h.eng.HandleEvent(ctx, turnEnded("t1"))[0].Outcome; o != OutcomeSkippedCooldown {
		t.Fatalf("29s = %s", o)
	}
	h.clock.Advance(time.Second)
	if o := h.eng.HandleEvent(ctx, turnEnded("t1"))[0].Outcome; o != OutcomeExecuted {
		t.Fatalf("30s = %s", o)
	}
	if h.disp.count() != 3 {
		t.Fatalf("dispatch calls = %d, want 3 (skips must not dispatch)", h.disp.count())
	}
}

func TestAutomationZeroCooldownStillGuarded(t *testing.T) {
	r := enqueueRule("r1") // CooldownSeconds 0 from an unvalidated source -> default 30
	h := newHarness(t, r)
	h.eng.HandleEvent(context.Background(), turnEnded("t1"))
	if o := h.eng.HandleEvent(context.Background(), turnEnded("t1"))[0].Outcome; o != OutcomeSkippedCooldown {
		t.Fatalf("zero-cooldown rule unguarded: %s", o)
	}
}

func TestAutomationHourlyRateLimit(t *testing.T) {
	r := enqueueRule("r1")
	r.CooldownSeconds = 5
	r.MaxFiresPerHour = 3
	h := newHarness(t, r)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if o := h.eng.HandleEvent(ctx, turnEnded("t1"))[0].Outcome; o != OutcomeExecuted {
			t.Fatalf("fire %d = %s", i, o)
		}
		h.clock.Advance(10 * time.Second)
	}
	if o := h.eng.HandleEvent(ctx, turnEnded("t1"))[0].Outcome; o != OutcomeSkippedRateLimit {
		t.Fatalf("4th = %s, want skipped_rate_limit", o)
	}
	// Window is per rule, across threads.
	if o := h.eng.HandleEvent(ctx, turnEnded("t2"))[0].Outcome; o != OutcomeSkippedRateLimit {
		t.Fatalf("other thread = %s, want skipped_rate_limit", o)
	}
	// After the oldest fire ages out (fires at 0s,10s,20s; now 30s), jump to 3600s.
	h.clock.Advance(time.Hour - 30*time.Second) // now = 3600s: first fire (0s) is exactly 1h old -> out
	if o := h.eng.HandleEvent(ctx, turnEnded("t1"))[0].Outcome; o != OutcomeExecuted {
		t.Fatalf("after window = %s, want executed", o)
	}
	if h.disp.count() != 4 {
		t.Fatalf("dispatch calls = %d, want 4", h.disp.count())
	}
}

func TestAutomationHardCapAppliesToUnvalidatedRules(t *testing.T) {
	r := enqueueRule("r1")
	r.CooldownSeconds = 5
	r.MaxFiresPerHour = 10000
	h := newHarness(t, r)
	executed := 0
	for i := 0; i < 70; i++ {
		if h.eng.HandleEvent(context.Background(), turnEnded("t1"))[0].Outcome == OutcomeExecuted {
			executed++
		}
		h.clock.Advance(6 * time.Second)
	}
	if executed != HardMaxFiresPerHour {
		t.Fatalf("executed = %d, want hard cap %d", executed, HardMaxFiresPerHour)
	}
}

func TestAutomationDispatchFailureRecordedAndCounted(t *testing.T) {
	h := newHarness(t, enqueueRule("r1"))
	h.disp.err = errors.New("queue full")
	recs := h.eng.HandleEvent(context.Background(), turnEnded("t1"))
	if recs[0].Outcome != OutcomeFailed || !strings.Contains(recs[0].Error, "queue full") {
		t.Fatalf("rec = %+v", recs[0])
	}
	// A failing action must not be retried by the next event inside cooldown.
	if o := h.eng.HandleEvent(context.Background(), turnEnded("t1"))[0].Outcome; o != OutcomeSkippedCooldown {
		t.Fatalf("after failure = %s", o)
	}
}

func TestAutomationDispatcherPanicAndTimeout(t *testing.T) {
	h := newHarness(t, enqueueRule("r1"))
	h.disp.panic = true
	rec := h.eng.HandleEvent(context.Background(), turnEnded("t1"))[0]
	if rec.Outcome != OutcomeFailed || !strings.Contains(rec.Error, "panic") {
		t.Fatalf("panic rec = %+v", rec)
	}

	disp := &fakeDispatcher{block: true}
	eng := NewEngine(EngineConfig{
		Rules:         func() ([]Rule, error) { return []Rule{enqueueRule("r1")}, nil },
		Dispatcher:    disp,
		ActionTimeout: 20 * time.Millisecond,
	})
	done := make(chan RunRecord, 1)
	go func() { done <- eng.HandleEvent(context.Background(), turnEnded("t1"))[0] }()
	select {
	case rec := <-done:
		if rec.Outcome != OutcomeFailed || !strings.Contains(rec.Error, "deadline") {
			t.Fatalf("timeout rec = %+v", rec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HandleEvent did not honor the per-action timeout")
	}
}

func TestAutomationActionKinds(t *testing.T) {
	loop := Rule{ID: "loop", Name: "loop", Enabled: true, TriggerEvent: TriggerTurnEnded, ActionKind: ActionStartLoop,
		ActionConfig: json.RawMessage(`{"kind":"queue-drain"}`)}
	wh := Rule{ID: "wh", Name: "wh", Enabled: true, TriggerEvent: TriggerTurnEnded, ActionKind: ActionWebhookNotify,
		ActionConfig: json.RawMessage(`{"url":"https://example.com/h","secret_ref":"s"}`)}
	other := enqueueRule("other")
	other.ActionConfig = json.RawMessage(`{"prompt":"hi","target_thread":"t9"}`)
	h := newHarness(t, loop, wh, other)
	h.eng.HandleEvent(context.Background(), turnEnded("t1"))
	if h.disp.count() != 3 {
		t.Fatalf("calls = %+v", h.disp.calls)
	}
	byKind := map[string]call{}
	for _, c := range h.disp.calls {
		byKind[c.kind] = c
	}
	if c := byKind[ActionStartLoop]; c.thread != "t1" || c.depth != 1 || c.origin != "loop" || string(c.cfg) != `{"kind":"queue-drain"}` {
		t.Fatalf("loop call = %+v", c)
	}
	if c := byKind[ActionWebhookNotify]; c.url != "https://example.com/h" || c.origin != "wh" {
		t.Fatalf("webhook call = %+v", c)
	}
	if c := byKind[ActionEnqueueMessage]; c.thread != "t9" || c.prompt != "hi" {
		t.Fatalf("enqueue call = %+v", c)
	}
}

func TestAutomationMissingTargetThreadFailsLoudly(t *testing.T) {
	h := newHarness(t, enqueueRule("r1"))
	recs := h.eng.HandleEvent(context.Background(), Event{Kind: TriggerTurnEnded})
	if recs[0].Outcome != OutcomeFailed || h.disp.count() != 0 {
		t.Fatalf("rec = %+v calls = %d", recs[0], h.disp.count())
	}
}

func TestAutomationRuleSourceErrorIsLoud(t *testing.T) {
	var got []RunRecord
	eng := NewEngine(EngineConfig{
		Rules:      func() ([]Rule, error) { return nil, errors.New("db down") },
		Dispatcher: &fakeDispatcher{},
		Recorder:   func(r RunRecord) { got = append(got, r) },
	})
	recs := eng.HandleEvent(context.Background(), turnEnded("t1"))
	if len(recs) != 1 || recs[0].Outcome != OutcomeFailed || !strings.Contains(recs[0].Error, "db down") || len(got) != 1 {
		t.Fatalf("recs = %+v got = %+v", recs, got)
	}
}

func TestAutomationNilDispatcherFailsLoudly(t *testing.T) {
	eng := NewEngine(EngineConfig{Rules: func() ([]Rule, error) { return []Rule{enqueueRule("r1")}, nil }})
	recs := eng.HandleEvent(context.Background(), turnEnded("t1"))
	if recs[0].Outcome != OutcomeFailed || !strings.Contains(recs[0].Error, "dispatcher") {
		t.Fatalf("rec = %+v", recs[0])
	}
}

// Concurrent identical events must fire exactly once (guard reservation is atomic).
func TestAutomationConcurrentEventsRespectCooldown(t *testing.T) {
	h := newHarness(t, enqueueRule("r1"))
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); h.eng.HandleEvent(context.Background(), turnEnded("t1")) }()
	}
	wg.Wait()
	if h.disp.count() != 1 {
		t.Fatalf("dispatch calls = %d, want exactly 1", h.disp.count())
	}
}
