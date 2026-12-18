package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// automationHarness is a Server (with a project + thread) whose automations
// routes are served from a private mux.
type automationHarness struct {
	t         *testing.T
	srv       *Server
	ts        *httptest.Server
	projectID string
	threadID  string
}

func newAutomationHarness(t *testing.T) *automationHarness {
	t.Helper()
	srv, projectID, threadID := newTestServerWithThread(t)
	srv.initAutomationsEngine()
	mux := http.NewServeMux()
	srv.registerAutomationRoutes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return &automationHarness{t: t, srv: srv, ts: ts, projectID: projectID, threadID: threadID}
}

func (h *automationHarness) do(method, path string, body any) (int, map[string]any) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal: %v", err)
		}
		rdr = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, h.ts.URL+path, rdr)
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var obj map[string]any
	_ = json.Unmarshal(raw, &obj)
	return resp.StatusCode, obj
}

func (h *automationHarness) createRule(body map[string]any) map[string]any {
	h.t.Helper()
	code, rule := h.do("POST", "/api/v1/automations", body)
	if code != http.StatusCreated {
		h.t.Fatalf("create rule: %d %v", code, rule)
	}
	return rule
}

func enqueueRuleBody(prompt string) map[string]any {
	return map[string]any{
		"name":          "follow up",
		"trigger_event": "turn.ended",
		"action_kind":   "enqueue_message",
		"action_config": map[string]any{"prompt": prompt},
	}
}

func (h *automationHarness) runs(ruleID string) []map[string]any {
	h.t.Helper()
	code, obj := h.do("GET", "/api/v1/automations/"+ruleID+"/runs", nil)
	if code != http.StatusOK {
		h.t.Fatalf("list runs: %d %v", code, obj)
	}
	var out []map[string]any
	for _, r := range obj["runs"].([]any) {
		out = append(out, r.(map[string]any))
	}
	return out
}

func (h *automationHarness) waitRuns(ruleID string, n int) []map[string]any {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		runs := h.runs(ruleID)
		if len(runs) >= n {
			return runs
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %d runs of %s, have %d", n, ruleID, len(runs))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAutomationHTTP_CRUD(t *testing.T) {
	h := newAutomationHarness(t)

	body := enqueueRuleBody("check {{branch}}")
	body["project_id"] = h.projectID
	body["filter"] = map[string]any{"state": "failed"}
	rule := h.createRule(body)
	id, _ := rule["id"].(string)
	if id == "" {
		t.Fatalf("no id: %v", rule)
	}
	if rule["enabled"] != true {
		t.Errorf("enabled should default to true: %v", rule["enabled"])
	}
	if rule["cooldown_seconds"].(float64) != 30 || rule["max_fires_per_hour"].(float64) != 10 {
		t.Errorf("guardrail defaults not applied: %v", rule)
	}
	if f, _ := rule["filter"].(map[string]any); f["state"] != "failed" {
		t.Errorf("filter not an object round-trip: %v", rule["filter"])
	}
	if ac, _ := rule["action_config"].(map[string]any); ac["prompt"] != "check {{branch}}" {
		t.Errorf("action_config: %v", rule["action_config"])
	}

	code, list := h.do("GET", "/api/v1/automations", nil)
	if code != 200 || len(list["rules"].([]any)) != 1 {
		t.Fatalf("list: %d %v", code, list)
	}
	code, list = h.do("GET", "/api/v1/automations?project_id=proj_other", nil)
	if code != 200 || len(list["rules"].([]any)) != 0 {
		t.Fatalf("project-filtered list should hide scoped rule: %d %v", code, list)
	}

	code, got := h.do("GET", "/api/v1/automations/"+id, nil)
	if code != 200 || got["rule"].(map[string]any)["id"] != id {
		t.Fatalf("get: %d %v", code, got)
	}
	if runs, ok := got["runs"].([]any); !ok || len(runs) != 0 {
		t.Fatalf("get runs should be an empty array: %v", got["runs"])
	}

	code, upd := h.do("PATCH", "/api/v1/automations/"+id, map[string]any{"enabled": false, "name": "renamed", "cooldown_seconds": 2})
	if code != 200 {
		t.Fatalf("patch: %d %v", code, upd)
	}
	if upd["enabled"] != false || upd["name"] != "renamed" {
		t.Errorf("patch not applied: %v", upd)
	}
	if upd["cooldown_seconds"].(float64) != 5 {
		t.Errorf("cooldown should clamp to the minimum 5: %v", upd["cooldown_seconds"])
	}
	if upd["trigger_event"] != "turn.ended" || upd["action_kind"] != "enqueue_message" {
		t.Errorf("patch clobbered untouched fields: %v", upd)
	}

	if code, _ := h.do("DELETE", "/api/v1/automations/"+id, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	for _, c := range []struct{ m, p string }{
		{"GET", "/api/v1/automations/" + id},
		{"PATCH", "/api/v1/automations/" + id},
		{"DELETE", "/api/v1/automations/" + id},
		{"GET", "/api/v1/automations/" + id + "/runs"},
	} {
		var b any
		if c.m == "PATCH" {
			b = map[string]any{"name": "x"}
		}
		if code, _ := h.do(c.m, c.p, b); code != http.StatusNotFound {
			t.Errorf("%s %s after delete = %d, want 404", c.m, c.p, code)
		}
	}
}

func TestAutomationHTTP_ValidationErrors(t *testing.T) {
	h := newAutomationHarness(t)

	bad := map[string]map[string]any{
		"missing name":      {"trigger_event": "turn.ended", "action_kind": "enqueue_message", "action_config": map[string]any{"prompt": "x"}},
		"bad trigger":       {"name": "n", "trigger_event": "nope", "action_kind": "enqueue_message", "action_config": map[string]any{"prompt": "x"}},
		"bad action":        {"name": "n", "trigger_event": "turn.ended", "action_kind": "nuke", "action_config": map[string]any{}},
		"empty prompt":      {"name": "n", "trigger_event": "turn.ended", "action_kind": "enqueue_message", "action_config": map[string]any{"prompt": " "}},
		"unknown cfg field": {"name": "n", "trigger_event": "turn.ended", "action_kind": "enqueue_message", "action_config": map[string]any{"prompt": "x", "bogus": 1}},
		"bad webhook url":   {"name": "n", "trigger_event": "turn.ended", "action_kind": "webhook_notify", "action_config": map[string]any{"url": "ftp://x"}},
		"bad loop kind":     {"name": "n", "trigger_event": "turn.ended", "action_kind": "start_loop", "action_config": map[string]any{"kind": "forever"}},
		"unknown project":   {"name": "n", "project_id": "proj_missing", "trigger_event": "turn.ended", "action_kind": "enqueue_message", "action_config": map[string]any{"prompt": "x"}},
	}
	for name, body := range bad {
		code, obj := h.do("POST", "/api/v1/automations", body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status %d (%v), want 400", name, code, obj)
		}
	}
	// Malformed JSON body.
	req, _ := http.NewRequest("POST", h.ts.URL+"/api/v1/automations", strings.NewReader("{nope"))
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("malformed JSON: %d, want 400", resp.StatusCode)
	}

	// Absence of side effect: no rejected request persisted a rule.
	if code, list := h.do("GET", "/api/v1/automations", nil); code != 200 || len(list["rules"].([]any)) != 0 {
		t.Fatalf("rejected creates leaked rules: %v", list)
	}

	// PATCH that would make a valid rule invalid is rejected and leaves it intact.
	rule := h.createRule(enqueueRuleBody("hello"))
	id := rule["id"].(string)
	if code, _ := h.do("PATCH", "/api/v1/automations/"+id, map[string]any{"trigger_event": "nope"}); code != http.StatusBadRequest {
		t.Errorf("invalid patch: %d, want 400", code)
	}
	if code, _ := h.do("PATCH", "/api/v1/automations/"+id, map[string]any{"action_kind": "webhook_notify"}); code != http.StatusBadRequest {
		t.Errorf("patch to webhook with enqueue config: %d, want 400", code)
	}
	_, got := h.do("GET", "/api/v1/automations/"+id, nil)
	if got["rule"].(map[string]any)["trigger_event"] != "turn.ended" {
		t.Errorf("rejected patch mutated the rule: %v", got)
	}
	// Bad runs limit.
	if code, _ := h.do("GET", "/api/v1/automations/"+id+"/runs?limit=abc", nil); code != http.StatusBadRequest {
		t.Errorf("bad limit: %d, want 400", code)
	}
	// Test endpoint with an unknown thread.
	if code, _ := h.do("POST", "/api/v1/automations/"+id+"/test", map[string]any{"thread_id": "thr_missing"}); code != http.StatusNotFound {
		t.Errorf("test with unknown thread: %d, want 404", code)
	}
}

func TestAutomationHTTP_DryRunAndExecuteEnqueue(t *testing.T) {
	h := newAutomationHarness(t)
	body := enqueueRuleBody("fix {{branch}} in {{thread_id}}")
	body["filter"] = map[string]any{"state": "failed"}
	id := h.createRule(body)["id"].(string)

	// Dry run, matching: renders the prompt, executes nothing.
	code, res := h.do("POST", "/api/v1/automations/"+id+"/test", map[string]any{
		"thread_id": h.threadID, "payload": map[string]any{"state": "failed", "branch": "feat/x"},
	})
	if code != 200 || res["matched"] != true || res["executed"] != false {
		t.Fatalf("dry run: %d %v", code, res)
	}
	if want := "fix feat/x in " + h.threadID; res["rendered_prompt"] != want {
		t.Errorf("rendered_prompt = %q, want %q", res["rendered_prompt"], want)
	}
	if q := h.srv.store.ListQueuedMessages(h.threadID, true); len(q) != 0 {
		t.Fatalf("dry run enqueued %d messages", len(q))
	}
	if runs := h.runs(id); len(runs) != 0 {
		t.Fatalf("dry run recorded runs: %v", runs)
	}

	// execute=true but the filter does not match: nothing happens.
	_, res = h.do("POST", "/api/v1/automations/"+id+"/test", map[string]any{
		"thread_id": h.threadID, "payload": map[string]any{"state": "ok"}, "execute": true,
	})
	if res["matched"] != false || res["executed"] != false {
		t.Fatalf("non-matching execute: %v", res)
	}
	if q := h.srv.store.ListQueuedMessages(h.threadID, true); len(q) != 0 {
		t.Fatalf("non-matching execute enqueued %d messages", len(q))
	}

	// execute=true and matching: the prompt is enqueued and a run is recorded.
	_, res = h.do("POST", "/api/v1/automations/"+id+"/test", map[string]any{
		"thread_id": h.threadID, "payload": map[string]any{"state": "failed", "branch": "feat/x"}, "execute": true,
	})
	if res["matched"] != true || res["executed"] != true {
		t.Fatalf("execute: %v", res)
	}
	runs := res["runs"].([]any)
	if len(runs) != 1 || runs[0].(map[string]any)["outcome"] != "executed" {
		t.Fatalf("execute runs: %v", runs)
	}
	q := h.srv.store.ListQueuedMessages(h.threadID, true)
	if len(q) != 1 || q[0].Text != "fix feat/x in "+h.threadID {
		t.Fatalf("queue after execute: %+v", q)
	}
	if persisted := h.runs(id); len(persisted) != 1 || persisted[0]["outcome"] != "executed" {
		t.Fatalf("persisted runs: %v", persisted)
	}

	// A disabled rule can be dry-run but not executed.
	h.do("PATCH", "/api/v1/automations/"+id, map[string]any{"enabled": false})
	payload := map[string]any{"state": "failed"}
	_, res = h.do("POST", "/api/v1/automations/"+id+"/test", map[string]any{"thread_id": h.threadID, "payload": payload})
	if res["matched"] != true || res["rule_enabled"] != false {
		t.Fatalf("disabled dry run: %v", res)
	}
	if code, _ := h.do("POST", "/api/v1/automations/"+id+"/test", map[string]any{"thread_id": h.threadID, "payload": payload, "execute": true}); code != http.StatusConflict {
		t.Errorf("execute disabled rule: %d, want 409", code)
	}
	if q := h.srv.store.ListQueuedMessages(h.threadID, true); len(q) != 1 {
		t.Fatalf("disabled execute enqueued: %d items", len(q))
	}
}

func TestAutomationHTTP_WebhookDispatch(t *testing.T) {
	var mu sync.Mutex
	var gotHeaders http.Header
	var gotBody map[string]any
	status := http.StatusOK
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotHeaders = r.Header.Clone()
		gotBody = nil
		_ = json.Unmarshal(raw, &gotBody)
		st := status
		mu.Unlock()
		w.WriteHeader(st)
	}))
	t.Cleanup(hook.Close)

	h := newAutomationHarness(t)
	id := h.createRule(map[string]any{
		"name":          "notify",
		"trigger_event": "turn.ended",
		"action_kind":   "webhook_notify",
		"action_config": map[string]any{"url": hook.URL},
	})["id"].(string)

	_, res := h.do("POST", "/api/v1/automations/"+id+"/test", map[string]any{
		"thread_id": h.threadID, "payload": map[string]any{"summary": "done"}, "execute": true,
	})
	runs, _ := res["runs"].([]any)
	if res["executed"] != true || len(runs) != 1 || runs[0].(map[string]any)["outcome"] != "executed" {
		t.Fatalf("webhook execute: %v", res)
	}
	mu.Lock()
	if gotHeaders.Get("Content-Type") != "application/json" ||
		gotHeaders.Get("X-Workbench-Event") != "turn.ended" ||
		gotHeaders.Get("X-Workbench-Rule-ID") != id {
		t.Errorf("webhook headers: %v", gotHeaders)
	}
	ruleObj, _ := gotBody["rule"].(map[string]any)
	evObj, _ := gotBody["event"].(map[string]any)
	if ruleObj["id"] != id || ruleObj["name"] != "notify" || ruleObj["trigger_event"] != "turn.ended" {
		t.Errorf("webhook rule body: %v", gotBody)
	}
	if evObj["kind"] != "turn.ended" || evObj["thread_id"] != h.threadID {
		t.Errorf("webhook event body: %v", gotBody)
	}
	status = http.StatusInternalServerError
	mu.Unlock()

	// Non-2xx is a recorded failure (loud), not a silent success.
	_, res = h.do("POST", "/api/v1/automations/"+id+"/test", map[string]any{"thread_id": h.threadID, "execute": true})
	runs, _ = res["runs"].([]any)
	if len(runs) != 1 {
		t.Fatalf("failure runs: %v", res)
	}
	r0 := runs[0].(map[string]any)
	if r0["outcome"] != "failed" || !strings.Contains(r0["error"].(string), "500") {
		t.Errorf("non-2xx outcome: %v", r0)
	}
	persisted := h.runs(id)
	if len(persisted) != 2 || persisted[0]["outcome"] != "failed" || persisted[1]["outcome"] != "executed" {
		t.Errorf("persisted runs (newest first): %v", persisted)
	}
}

func TestAutomationHTTP_EventTriggerAndCooldown(t *testing.T) {
	h := newAutomationHarness(t)
	body := enqueueRuleBody("continue")
	body["cooldown_seconds"] = 3600
	id := h.createRule(body)["id"].(string)

	// Non-trigger kinds and a nil engine are no-ops.
	h.srv.dispatchAutomationEvent("queue.updated", eventRefs{threadID: h.threadID}, nil)
	saved := h.srv.automationsEngine
	h.srv.automationsEngine = nil
	h.srv.dispatchAutomationEvent("turn.ended", eventRefs{threadID: h.threadID}, nil)
	h.srv.automationsEngine = saved
	time.Sleep(50 * time.Millisecond)
	if runs := h.runs(id); len(runs) != 0 {
		t.Fatalf("no-op dispatch recorded runs: %v", runs)
	}

	// Two events on the same thread: project is resolved from the thread, one
	// executes, the other is cooled down.
	h.srv.dispatchAutomationEvent("turn.ended", eventRefs{threadID: h.threadID}, map[string]any{"summary": "a"})
	h.srv.dispatchAutomationEvent("turn.ended", eventRefs{threadID: h.threadID}, map[string]any{"summary": "b"})
	runs := h.waitRuns(id, 2)
	outcomes := map[string]int{}
	for _, r := range runs {
		outcomes[r["outcome"].(string)]++
	}
	if outcomes["executed"] != 1 || outcomes["skipped_cooldown"] != 1 {
		t.Fatalf("outcomes = %v, want 1 executed + 1 skipped_cooldown", outcomes)
	}
	if q := h.srv.store.ListQueuedMessages(h.threadID, true); len(q) != 1 || q[0].Text != "continue" {
		t.Fatalf("queue = %+v, want exactly one 'continue'", q)
	}

	// Recursion guard: an event stamped as automation-produced is skipped.
	h.srv.dispatchAutomationEvent("turn.ended", eventRefs{threadID: h.threadID},
		map[string]any{"origin_rule_id": id, "automation_depth": 1})
	runs = h.waitRuns(id, 3)
	if runs[0]["outcome"] != "skipped_recursion" {
		t.Fatalf("newest run = %v, want skipped_recursion", runs[0])
	}
	if q := h.srv.store.ListQueuedMessages(h.threadID, true); len(q) != 1 {
		t.Fatalf("recursion-guarded event enqueued: %d items", len(q))
	}

	// A rule scoped to this thread's project matches its events (project resolved from the thread).
	scoped := enqueueRuleBody("scoped")
	scoped["project_id"] = h.projectID
	scoped["trigger_event"] = "session.stopped"
	sid := h.createRule(scoped)["id"].(string)
	h.srv.dispatchAutomationEvent("session.stopped", eventRefs{threadID: h.threadID}, nil)
	h.waitRuns(sid, 1)

	// start_loop with no loops engine fails loudly with a recorded run.
	h.srv.loopsEngine = nil
	loopRule := h.createRule(map[string]any{
		"name": "loop", "trigger_event": "decision.held", "action_kind": "start_loop",
		"action_config": map[string]any{"kind": "queue-drain"},
	})["id"].(string)
	h.srv.dispatchAutomationEvent("decision.held", eventRefs{threadID: h.threadID}, nil)
	lr := h.waitRuns(loopRule, 1)
	if lr[0]["outcome"] != "failed" || !strings.Contains(lr[0]["error"].(string), "loops engine not initialized") {
		t.Fatalf("start_loop without engine: %v", lr[0])
	}
}
