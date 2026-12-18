package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// secretAuthRef is planted on a test endpoint; no tomte tool may ever echo it.
const secretAuthRef = "keychain:SUPER-SECRET-AUTH-REF"

// tomteToolEnv is a test server plus direct handles on the eight tools.
type tomteToolEnv struct {
	*testServer
}

func newTomteToolEnv(t *testing.T, mutate func(*Config)) *tomteToolEnv {
	t.Helper()
	return &tomteToolEnv{newTestServerWith(t, mutate)}
}

// run executes a tool and decodes its JSON output. wantErr = true returns the
// error string instead of failing the test on a tool error.
func (e *tomteToolEnv) run(tool toolpkg.Tool, args map[string]any) (map[string]any, string) {
	e.t.Helper()
	res := tool.Execute(args)
	if res.Error != "" {
		return nil, res.Error
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		e.t.Fatalf("%s output is not JSON: %v\n%s", tool.Name(), err, res.Output)
	}
	return out, ""
}

func (e *tomteToolEnv) mustRun(tool toolpkg.Tool, args map[string]any) map[string]any {
	e.t.Helper()
	out, errStr := e.run(tool, args)
	if errStr != "" {
		e.t.Fatalf("%s(%v) failed: %s", tool.Name(), args, errStr)
	}
	return out
}

func (e *tomteToolEnv) tools() (create, update, pause, wake, run, del, list, get toolpkg.Tool) {
	s := e.srv
	return &tomteCreateTool{server: s}, &tomteUpdateTool{server: s},
		&tomtePauseWakeTool{server: s, pause: true}, &tomtePauseWakeTool{server: s},
		&tomteRunTool{server: s}, &tomteDeleteTool{server: s},
		&tomteListTool{server: s}, &tomteGetTool{server: s}
}

func (e *tomteToolEnv) addEndpoint(name string) storepkg.InferenceEndpoint {
	e.t.Helper()
	ep, err := e.srv.store.CreateEndpoint(storepkg.InferenceEndpoint{Name: name, BaseURL: "http://127.0.0.1:1/v1", AuthRef: secretAuthRef})
	if err != nil {
		e.t.Fatal(err)
	}
	return ep
}

func TestTomteToolCreateChuckNorse(t *testing.T) {
	e := newTomteToolEnv(t, nil)
	create, update, _, _, _, _, _, get := e.tools()
	repo := newCommittedRepo(t)
	proj := e.openProject(repo, nil)
	pid := str(proj, "id")
	ep := e.addEndpoint("Cyber Box")

	// Full spec: friendly endpoint name (mixed case), snake_case + camelCase
	// aliases, project ids as a comma string.
	out := e.mustRun(create, map[string]any{
		"name": "Chuck Norse", "role": "Release gatekeeper",
		"soul_md":    "# Soul\nBe terse.",
		"projectIds": pid,
		"harness":    "native", "endpoint": "cyber BOX", "model": "qwen",
		"autonomyLevel": "chores", "loop_preset": "verify-fix",
		"schedule": map[string]any{"type": "interval", "everyMs": 3600000},
	})
	tm := obj(out, "tomte")
	id := str(tm, "id")
	if !strings.HasPrefix(id, "tomte_") || str(out, "url_hash") != "#tomte/"+id {
		t.Fatalf("create output = %v", out)
	}
	if str(tm, "name") != "Chuck Norse" || str(tm, "role") != "Release gatekeeper" || str(tm, "soul_md") != "# Soul\nBe terse." ||
		str(tm, "autonomy_level") != "chores" || str(tm, "loop_preset") != "verify-fix" || str(tm, "model") != "qwen" ||
		str(tm, "endpoint_id") != ep.ID || str(tm, "harness") != "native" {
		t.Fatalf("created tomte = %v", tm)
	}
	if ids, _ := tm["project_ids"].([]any); len(ids) != 1 || ids[0] != pid {
		t.Fatalf("project_ids = %v", tm["project_ids"])
	}
	if tm["schedule_summary"] == nil || tm["schedule_id"] == nil {
		t.Fatalf("interval schedule not linked: %v", tm)
	}
	// The backing thread carries the autonomy's access mode and the endpoint.
	st := e.srv.store.ListTomtes()[0]
	th, _ := e.srv.store.GetThread(st.ThreadID)
	if th.AccessMode != modeStandard || th.EndpointID == nil || *th.EndpointID != ep.ID || th.Kind != storepkg.ThreadKindTomte {
		t.Fatalf("backing thread = %+v", th)
	}
	// The same record is reachable by tomte_get.
	got := e.mustRun(get, map[string]any{"tomteId": id})
	if str(obj(got, "tomte"), "id") != id || str(got, "url_hash") != "#tomte/"+id {
		t.Fatalf("tomte_get = %v", got)
	}
	for _, k := range []string{"held", "questions", "journal"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("tomte_get missing %q: %v", k, got)
		}
	}

	// Endpoint by exact ID; fixed_time schedule via time_of_day (snake_case),
	// and via timeOfDay (camelCase) as a JSON string.
	out = e.mustRun(create, map[string]any{
		"name": "Fixed Fred", "role": "Nightly", "endpoint_id": ep.ID,
		"schedule": map[string]any{"type": "fixed_time", "time_of_day": "03:30", "weekdays": []any{1.0, 3.0}},
	})
	if tm := obj(out, "tomte"); str(tm, "endpoint_id") != ep.ID || tm["schedule_id"] == nil {
		t.Fatalf("fixed_time create = %v", tm)
	}
	out = e.mustRun(create, map[string]any{
		"name": "Camel Cora", "role": "Daily", "schedule": `{"type":"fixed_time","timeOfDay":"07:00"}`,
	})
	if tm := obj(out, "tomte"); tm["schedule_id"] == nil {
		t.Fatalf("JSON-string camelCase schedule not applied: %v", tm)
	}
	// Multi-time via times_of_day (snake_case list) round-trips through the
	// MCP tool with a joined human summary and sorted stored times.
	out = e.mustRun(create, map[string]any{
		"name": "Twice Tess", "role": "Twice daily",
		"schedule": map[string]any{"type": "fixed_time", "times_of_day": []any{"16:00", "07:30"}},
	})
	tm2 := obj(out, "tomte")
	if tm2["schedule_id"] == nil || str(tm2, "schedule_summary") != "at 07:30, 16:00" {
		t.Fatalf("multi-time create = %v", tm2)
	}
	if task, ok := e.srv.store.GetScheduledTask(str(tm2, "schedule_id")); ok {
		mspec, err := parseScheduleSpec(task.ScheduleJSON, 1)
		if err != nil || strings.Join(mspec.TimesOfDay, ",") != "07:30,16:00" || mspec.TimeOfDay != "07:30" {
			t.Fatalf("stored multi-time = %+v (%v)", mspec, err)
		}
	} else {
		t.Fatal("multi-time create left no scheduled task")
	}
	// tomte_update can replace it with camelCase timesOfDay.
	tid := str(tm2, "id")
	upd := e.mustRun(update, map[string]any{"tomte_id": tid, "schedule": `{"type":"fixed_time","timesOfDay":["08:30","17:00"]}`})
	if utm := obj(upd, "tomte"); str(utm, "schedule_summary") != "at 08:30, 17:00" {
		t.Fatalf("multi-time update = %v", utm)
	}
	// Defaults: required fields only → ask_first, native.
	out = e.mustRun(create, map[string]any{"name": "Plain", "role": "r", "paused": true})
	if tm := obj(out, "tomte"); str(tm, "autonomy_level") != "ask_first" || str(tm, "harness") != "native" || tm["paused"] != true {
		t.Fatalf("defaults = %v", tm)
	}
}

func TestTomteToolCreateRefusals(t *testing.T) {
	e := newTomteToolEnv(t, nil)
	create, update, _, _, _, _, _, _ := e.tools()
	e.addEndpoint("Dup")
	e.addEndpoint("dup")
	arch := e.addEndpoint("Old")
	arch.ArchivedAt = ptrStr("2026-01-01T00:00:00Z")
	if err := e.srv.store.UpdateEndpoint(arch); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing role", map[string]any{"name": "x"}, "role is required"},
		{"unknown schedule key", map[string]any{"name": "x", "role": "r", "schedule": map[string]any{"type": "interval", "every_ms": 60000, "bogus": 1}}, "unknown schedule key bogus"},
		{"short interval", map[string]any{"name": "x", "role": "r", "schedule": map[string]any{"type": "interval", "everyMs": 10}}, ""},
		{"bad schedule type", map[string]any{"name": "x", "role": "r", "schedule": map[string]any{"type": "webhook"}}, "interval or fixed_time"},
		{"schedule not object", map[string]any{"name": "x", "role": "r", "schedule": 5}, "schedule must be an object"},
		{"unknown endpoint", map[string]any{"name": "x", "role": "r", "endpoint_id": "nope"}, "unknown endpoint nope"},
		{"ambiguous endpoint", map[string]any{"name": "x", "role": "r", "endpoint_id": "DUP"}, "ambiguous endpoint name"},
		{"archived endpoint id", map[string]any{"name": "x", "role": "r", "endpoint_id": arch.ID}, "archived"},
		{"archived endpoint name is unknown", map[string]any{"name": "x", "role": "r", "endpoint": "old"}, "unknown endpoint old"},
		{"bad autonomy", map[string]any{"name": "x", "role": "r", "autonomy_level": "god"}, ""},
		{"bad project", map[string]any{"name": "x", "role": "r", "project_ids": []any{"p_nope"}}, "unknown project"},
		{"non-string name", map[string]any{"name": 5, "role": "r"}, "name must be a string"},
		{"non-string project", map[string]any{"name": "x", "role": "r", "project_ids": []any{1.0}}, "project_ids must contain only strings"},
		{"bad paused", map[string]any{"name": "x", "role": "r", "paused": "maybe"}, "paused must be a boolean"},
	}
	for _, c := range cases {
		_, msg := e.run(create, c.args)
		if msg == "" || !strings.Contains(msg, c.want) {
			t.Errorf("%s: error = %q, want contains %q", c.name, msg, c.want)
		}
	}
	// Absence of side effect: every refusal above left no Tomte behind.
	if n := len(e.srv.store.ListTomtes()); n != 0 {
		t.Fatalf("refused creates left %d tomtes behind", n)
	}
	if _, msg := e.run(update, map[string]any{"tomte_id": "tm_nope", "name": "x"}); !strings.Contains(msg, "not found") && !strings.Contains(msg, "tomte tm_nope") {
		t.Fatalf("update of unknown tomte = %q", msg)
	}
	if _, msg := e.run(update, map[string]any{}); !strings.Contains(msg, "tomte_id is required") {
		t.Fatalf("update without id = %q", msg)
	}
}

func ptrStr(s string) *string { return &s }

func TestResolveTomteEndpoint(t *testing.T) {
	e := newTomteToolEnv(t, nil)
	a := e.addEndpoint("Alpha")
	e.addEndpoint("Twin")
	e.addEndpoint("TWIN")
	if id, err := e.srv.resolveTomteEndpoint("  "); id != "" || err != nil {
		t.Fatalf("blank = %q, %v", id, err)
	}
	if id, err := e.srv.resolveTomteEndpoint(" " + a.ID + " "); id != a.ID || err != nil {
		t.Fatalf("by id = %q, %v", id, err)
	}
	if id, err := e.srv.resolveTomteEndpoint("alPHA"); id != a.ID || err != nil {
		t.Fatalf("by name = %q, %v", id, err)
	}
	if _, err := e.srv.resolveTomteEndpoint("twin"); err == nil || !strings.Contains(err.Error(), "ambiguous endpoint name") {
		t.Fatalf("ambiguous = %v", err)
	}
	if _, err := e.srv.resolveTomteEndpoint("zzz"); err == nil || !strings.Contains(err.Error(), "unknown endpoint zzz: known endpoints:") {
		t.Fatalf("unknown = %v", err)
	}
	// The HTTP path resolves names too (the shared code path).
	h := newTomteHarness(t, nil)
	hep, _ := h.srv.store.CreateEndpoint(storepkg.InferenceEndpoint{Name: "Http Name", BaseURL: "http://127.0.0.1:1/v1", AuthRef: "none"})
	code, body := h.obj(http.MethodPost, "/api/v1/tomtes", map[string]any{"name": "n", "role": "r", "endpoint_id": "http name"})
	if code != http.StatusCreated || str(body, "endpoint_id") != hep.ID {
		t.Fatalf("HTTP create by endpoint name = %d %v", code, body)
	}
}

func TestTomteToolListNeverLeaksSecrets(t *testing.T) {
	e := newTomteToolEnv(t, nil)
	create, _, _, _, _, _, list, _ := e.tools()
	ep := e.addEndpoint("Visible")
	gone := e.addEndpoint("Archived One")
	gone.ArchivedAt = ptrStr("2026-01-01T00:00:00Z")
	if err := e.srv.store.UpdateEndpoint(gone); err != nil {
		t.Fatal(err)
	}
	e.mustRun(create, map[string]any{"name": "Lister", "role": "r", "soul_md": "PRIVATE-SOUL-TEXT", "endpoint_id": ep.ID})

	res := list.Execute(map[string]any{})
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	for _, leak := range []string{"auth_ref", secretAuthRef, "SUPER-SECRET", "base_url", "127.0.0.1:1", "Archived One"} {
		if strings.Contains(res.Output, leak) {
			t.Errorf("tomte_list leaked %q:\n%s", leak, res.Output)
		}
	}
	if strings.Contains(res.Output, "PRIVATE-SOUL-TEXT") {
		t.Error("tomte_list must stay compact: soul_md belongs to tomte_get")
	}
	var out struct {
		Tomtes    []map[string]any `json:"tomtes"`
		Endpoints []map[string]any `json:"available_endpoints"`
		Harnesses []map[string]any `json:"available_harnesses"`
	}
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Tomtes) != 1 || str(out.Tomtes[0], "name") != "Lister" || out.Tomtes[0]["url_hash"] == nil {
		t.Fatalf("tomtes = %v", out.Tomtes)
	}
	for _, k := range []string{"id", "name", "role", "mood", "evidence_chip", "autonomy_level", "harness", "endpoint_id", "model",
		"project_ids", "schedule_summary", "paused", "thread_id", "pending_holds", "pending_questions", "last_run_at"} {
		if _, ok := out.Tomtes[0][k]; !ok {
			t.Errorf("tomte_list entry missing %q", k)
		}
	}
	if len(out.Endpoints) != 1 || str(out.Endpoints[0], "id") != ep.ID || str(out.Endpoints[0], "name") != "Visible" || len(out.Endpoints[0]) != 2 {
		t.Fatalf("available_endpoints = %v", out.Endpoints)
	}
	foundNative := false
	for _, h := range out.Harnesses {
		if str(h, "id") == "native" && h["available"] == true && str(h, "label") != "" {
			foundNative = true
		}
	}
	if !foundNative {
		t.Fatalf("available_harnesses = %v", out.Harnesses)
	}
}

func TestTomteToolUpdatePartial(t *testing.T) {
	e := newTomteToolEnv(t, nil)
	create, update, _, _, _, _, _, _ := e.tools()
	repo := newCommittedRepo(t)
	pid := str(e.openProject(repo, nil), "id")
	ep := e.addEndpoint("Box")
	tm := obj(e.mustRun(create, map[string]any{
		"name": "Orig", "role": "Original role", "soul_md": "first soul", "project_ids": []any{pid},
		"endpoint_id": ep.ID, "model": "qwen", "autonomy_level": "chores", "loop_preset": "audit",
		"schedule": map[string]any{"type": "interval", "every_ms": 120000},
	}), "tomte")
	id := str(tm, "id")
	schedID := str(tm, "schedule_id")

	// Only the soul changes: everything else is untouched, schedule kept.
	up := obj(e.mustRun(update, map[string]any{"tomteId": id, "soulMd": "second soul"}), "tomte")
	if str(up, "soul_md") != "second soul" || str(up, "name") != "Orig" || str(up, "role") != "Original role" ||
		str(up, "autonomy_level") != "chores" || str(up, "loop_preset") != "audit" || str(up, "endpoint_id") != ep.ID ||
		str(up, "model") != "qwen" || str(up, "schedule_id") != schedID {
		t.Fatalf("partial update changed untouched fields: %v", up)
	}
	if ids, _ := up["project_ids"].([]any); len(ids) != 1 {
		t.Fatalf("project_ids wiped: %v", up["project_ids"])
	}
	// Rename + replace the schedule (camelCase fixed_time).
	up = obj(e.mustRun(update, map[string]any{
		"id": id, "name": "Renamed", "schedule": map[string]any{"type": "fixed_time", "timeOfDay": "04:15"},
	}), "tomte")
	if str(up, "name") != "Renamed" || str(up, "schedule_id") != schedID || str(up, "soul_md") != "second soul" {
		t.Fatalf("rename/reschedule = %v", up)
	}
	if sum := str(up, "schedule_summary"); !strings.Contains(sum, "04:15") {
		t.Fatalf("schedule_summary = %q", sum)
	}
	// Autonomy change moves the backing thread's access mode.
	e.mustRun(update, map[string]any{"tomte_id": id, "autonomy_level": "ask_first"})
	st, _ := e.srv.store.GetTomte(id)
	if th, _ := e.srv.store.GetThread(st.ThreadID); th.AccessMode != modeManaged {
		t.Fatalf("access mode after autonomy change = %q", th.AccessMode)
	}
	// schedule: null clears it (and removes the linked task).
	up = obj(e.mustRun(update, map[string]any{"tomte_id": id, "schedule": nil}), "tomte")
	if up["schedule_id"] != nil || up["schedule_summary"] != nil {
		t.Fatalf("schedule: null did not clear: %v", up)
	}
	if _, ok := e.srv.store.GetScheduledTask(schedID); ok {
		t.Fatal("linked scheduled task survived schedule: null")
	}
	if str(up, "name") != "Renamed" || str(up, "soul_md") != "second soul" {
		t.Fatalf("schedule: null wiped other fields: %v", up)
	}
	// Endpoint by name on update; clearing with "".
	up = obj(e.mustRun(update, map[string]any{"tomte_id": id, "endpoint_id": "box"}), "tomte")
	if str(up, "endpoint_id") != ep.ID {
		t.Fatalf("endpoint by name on update = %v", up)
	}
	// A refused update changes nothing.
	if _, msg := e.run(update, map[string]any{"tomte_id": id, "name": "Should Not Stick", "schedule": map[string]any{"type": "bogus"}}); msg == "" {
		t.Fatal("invalid schedule accepted")
	}
	if cur, _ := e.srv.store.GetTomte(id); cur.Name != "Renamed" {
		t.Fatalf("refused update leaked name %q", cur.Name)
	}
	if _, msg := e.run(update, map[string]any{"tomte_id": id}); !strings.Contains(msg, "nothing to update") {
		t.Fatalf("empty update = %q", msg)
	}
}

func TestTomteToolPauseWakeRunDelete(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "round done"})
	e := newTomteToolEnv(t, func(c *Config) { c.InferenceURL = stub.base(); c.InferenceAPIKey = "k" })
	create, _, pause, wake, run, del, _, get := e.tools()
	tm := obj(e.mustRun(create, map[string]any{
		"name": "Cycle", "role": "r", "schedule": map[string]any{"type": "interval", "every_ms": 3600000},
	}), "tomte")
	id, tid, schedID := str(tm, "id"), str(tm, "thread_id"), str(tm, "schedule_id")

	// pause: row + schedule both flip.
	p := obj(e.mustRun(pause, map[string]any{"tomte_id": id}), "tomte")
	if p["paused"] != true {
		t.Fatalf("pause = %v", p)
	}
	if task, _ := e.srv.store.GetScheduledTask(schedID); task.Enabled {
		t.Fatal("pause left the schedule enabled")
	}
	// A paused tomte refuses to run — and starts no session (absence of effect).
	if _, msg := e.run(run, map[string]any{"tomte_id": id}); !strings.Contains(msg, "paused") {
		t.Fatalf("run while paused = %q", msg)
	}
	if len(e.srv.store.ListMessages(tid)) != 0 {
		t.Fatal("refused run wrote to the transcript")
	}
	// wake
	w := obj(e.mustRun(wake, map[string]any{"tomte_id": id}), "tomte")
	if w["paused"] != false {
		t.Fatalf("wake = %v", w)
	}
	if task, _ := e.srv.store.GetScheduledTask(schedID); !task.Enabled {
		t.Fatal("wake left the schedule disabled")
	}
	// run with a custom prompt
	r := e.mustRun(run, map[string]any{"tomte_id": id, "prompt": "check the logs"})
	sid := str(r, "session_id")
	if sid == "" || str(r, "url_hash") != "#tomte/"+id || obj(r, "tomte") == nil {
		t.Fatalf("run = %v", r)
	}
	waitTerminal(t, e.testServer, sid)
	if msgs := e.srv.store.ListMessages(tid); len(msgs) == 0 || msgs[0].Text != "check the logs" {
		t.Fatalf("transcript = %+v", msgs)
	}
	got := e.mustRun(get, map[string]any{"tomte_id": id})
	if str(obj(got, "tomte"), "mood") != "done" {
		t.Fatalf("mood after run = %v", obj(got, "tomte"))
	}

	// delete: self-delete from the Tomte's own thread is refused…
	selfDel := &tomteDeleteTool{server: e.srv, threadID: tid}
	if _, msg := e.run(selfDel, map[string]any{"tomte_id": id}); !strings.Contains(msg, "cannot delete itself") {
		t.Fatalf("self delete = %q", msg)
	}
	if _, ok := e.srv.store.GetTomte(id); !ok {
		t.Fatal("refused self-delete removed the tomte")
	}
	// …a delete from elsewhere archives the thread, drops the schedule and row.
	d := e.mustRun(del, map[string]any{"tomte_id": id})
	if d["deleted"] != true || str(d, "tomte_id") != id {
		t.Fatalf("delete = %v", d)
	}
	if _, ok := e.srv.store.GetTomte(id); ok {
		t.Fatal("tomte row survived delete")
	}
	if th, _ := e.srv.store.GetThread(tid); th.ArchivedAt == nil {
		t.Fatal("backing thread not archived")
	}
	if _, ok := e.srv.store.GetScheduledTask(schedID); ok {
		t.Fatal("schedule survived delete")
	}
	for _, tool := range []toolpkg.Tool{pause, wake, run, del, get} {
		if _, msg := e.run(tool, map[string]any{"tomte_id": id}); !strings.Contains(msg, "not found") && !strings.Contains(msg, id) {
			t.Errorf("%s on a deleted tomte = %q", tool.Name(), msg)
		}
	}
}

// TestTomteToolsMatchHTTPSemantics pins that the tools and the HTTP handlers
// share the lifecycle methods: same refusal text for the same condition.
func TestTomteToolsMatchHTTPSemantics(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{"name": "Same", "role": "r"})
	id := str(tm, "id")
	if code, _ := h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/pause", nil); code != http.StatusOK {
		t.Fatalf("http pause = %d", code)
	}
	code, body := h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/run", nil)
	if code != http.StatusConflict {
		t.Fatalf("http run while paused = %d %v", code, body)
	}
	res := (&tomteRunTool{server: h.srv}).Execute(map[string]any{"tomte_id": id})
	if res.Error != str(body, "error") {
		t.Fatalf("tool error %q != http error %q", res.Error, str(body, "error"))
	}
}

func TestTomteToolsRegistration(t *testing.T) {
	e := newTomteToolEnv(t, nil)
	readOnly := []string{tomteListToolName, tomteGetToolName}
	mutating := []string{tomteCreateToolName, tomteUpdateToolName, tomtePauseToolName, tomteWakeToolName, tomteRunToolName, tomteDeleteToolName}
	has := func(names []string) map[string]bool {
		m := map[string]bool{}
		for _, n := range names {
			m[n] = true
		}
		return m
	}
	d0, child := has(e.srv.builtinWorkbenchToolNames(false)), has(e.srv.builtinWorkbenchToolNames(true))
	for _, n := range readOnly {
		if !d0[n] || !child[n] {
			t.Errorf("%s must be registered at depth 0 and for children", n)
		}
	}
	for _, n := range mutating {
		if !d0[n] {
			t.Errorf("%s missing at depth 0", n)
		}
		if child[n] {
			t.Errorf("%s leaked into the child tool set", n)
		}
		if !tomteMutatingToolNames[n] {
			t.Errorf("%s missing from tomteMutatingToolNames", n)
		}
	}
}

// --- policy -----------------------------------------------------------------------

func TestTomteToolPolicyTiers(t *testing.T) {
	mutating := []string{tomteCreateToolName, tomteUpdateToolName, tomtePauseToolName, tomteWakeToolName, tomteRunToolName, tomteDeleteToolName}
	for _, mode := range []string{modeManaged, modeStandard, modeUnmanaged} {
		for _, tool := range []string{tomteListToolName, tomteGetToolName} {
			if tier, rule, _ := classify(mode, tool, nil, "/ws"); tier != tierFree || rule != "tomte.read" {
				t.Errorf("%s/%s = %s/%s, want free/tomte.read", mode, tool, tier, rule)
			}
		}
	}
	wantHeld := map[string]string{
		tomteCreateToolName: "tomte.create", tomteUpdateToolName: "tomte.update", tomteDeleteToolName: "tomte.delete",
		tomtePauseToolName: "tomte.lifecycle", tomteWakeToolName: "tomte.lifecycle", tomteRunToolName: "tomte.lifecycle",
	}
	wantFree := map[string]string{
		tomteCreateToolName: "tomte.create.unmanaged", tomteUpdateToolName: "tomte.update.unmanaged", tomteDeleteToolName: "tomte.delete.unmanaged",
		tomtePauseToolName: "tomte.lifecycle.unmanaged", tomteWakeToolName: "tomte.lifecycle.unmanaged", tomteRunToolName: "tomte.lifecycle.unmanaged",
	}
	args := map[string]any{"tomte_id": "tm_7_abc", "name": "Chuck Norse", "role": "Gatekeeper", "autonomy_level": "chores"}
	for _, tool := range mutating {
		for _, mode := range []string{modeManaged, modeStandard} {
			tier, rule, reason := classify(mode, tool, args, "/ws")
			if tier != tierHeld || rule != wantHeld[tool] {
				t.Errorf("%s/%s = %s/%s, want held/%s", mode, tool, tier, rule, wantHeld[tool])
			}
			if tool == tomteCreateToolName {
				if !strings.Contains(reason, `create tomte "Chuck Norse" (autonomy=chores)`) || !strings.Contains(reason, "Gatekeeper") {
					t.Errorf("create reason = %q", reason)
				}
			} else if !strings.Contains(reason, "tm_7_abc") {
				t.Errorf("%s reason %q does not name the tomte", tool, reason)
			}
		}
		if tier, rule, _ := classify(modeUnmanaged, tool, args, "/ws"); tier != tierFree || rule != wantFree[tool] {
			t.Errorf("unmanaged/%s = %s/%s, want free/%s", tool, tier, rule, wantFree[tool])
		}
	}
	// camelCase spellings reach the reasons too.
	if _, _, reason := classify(modeStandard, tomteCreateToolName, map[string]any{"name": "N", "autonomyLevel": "trusted"}, "/ws"); !strings.Contains(reason, "autonomy=trusted") {
		t.Errorf("camelCase autonomy missing from reason %q", reason)
	}
	if _, _, reason := classify(modeStandard, tomteUpdateToolName, map[string]any{"tomteId": "tm_9"}, "/ws"); !strings.Contains(reason, "tm_9") {
		t.Errorf("camelCase id missing from reason %q", reason)
	}
}

// TestTomteToolsHeldForTomteScope is the security boundary: a Tomte session —
// trusted/unmanaged included — can never manage Tomtes without the operator.
func TestTomteToolsHeldForTomteScope(t *testing.T) {
	scope := &tomtePolicyScope{TomteID: "tm_self", ProjectIDs: map[string]bool{}}
	args := map[string]any{"tomte_id": "tm_other", "name": "Peer", "role": "r", "autonomy_level": "trusted"}
	for _, mode := range []string{modeUnmanaged, modeStandard, modeManaged} {
		p := tomteScopedPolicy(mode, scope)
		for tool := range tomteMutatingToolNames {
			tier, rule, reason := classifyScoped(p, tool, args)
			if tier != tierHeld {
				t.Errorf("%s/%s under tomte scope = %s, want held", mode, tool, tier)
			}
			if mode == modeUnmanaged {
				if rule != "tomte.manage.self_scope" || reason != "tomte cannot create, modify, run, or delete tomtes without operator approval" {
					t.Errorf("unmanaged tomte/%s = %s / %q", tool, rule, reason)
				}
			}
		}
		// Reads stay free for a Tomte.
		for _, tool := range []string{tomteListToolName, tomteGetToolName} {
			if tier, _, _ := classifyScoped(p, tool, args); tier != tierFree {
				t.Errorf("%s/%s under tomte scope = %s, want free", mode, tool, tier)
			}
		}
	}
	// The same tools stay free for an ordinary (non-Tomte) unmanaged thread.
	p := newTieredPolicy(nil, "th_plain", "s1", modeUnmanaged, "/ws", nil, nil, nil)
	if tier, rule, _ := classifyScoped(p, tomteCreateToolName, args); tier != tierFree || rule != "tomte.create.unmanaged" {
		t.Errorf("plain unmanaged create = %s/%s", tier, rule)
	}
}

// --- review fixes ------------------------------------------------------------------

// archiveEndpoint marks an endpoint archived (the store row, as the archive
// handler does).
func archiveEndpoint(t *testing.T, srv *Server, ep storepkg.InferenceEndpoint) {
	t.Helper()
	ep.ArchivedAt = ptrStr("2026-01-01T00:00:00Z")
	if err := srv.store.UpdateEndpoint(ep); err != nil {
		t.Fatal(err)
	}
}

// P1-2: the edit form re-sends the Tomte's current endpoint. Once that endpoint
// is archived, a rename / soul edit must still go through; only a switch to a
// different archived endpoint is refused.
func TestTomteUpdateKeepsArchivedCurrentEndpoint(t *testing.T) {
	h := newTomteHarness(t, nil)
	cur, _ := h.srv.store.CreateEndpoint(storepkg.InferenceEndpoint{Name: "Current", BaseURL: "http://127.0.0.1:1/v1", AuthRef: "none"})
	other, _ := h.srv.store.CreateEndpoint(storepkg.InferenceEndpoint{Name: "Other", BaseURL: "http://127.0.0.1:1/v1", AuthRef: "none"})
	tm := h.createTomte(map[string]any{"name": "Keeper", "role": "r", "endpoint_id": cur.ID, "soul_md": "old"})
	id := str(tm, "id")
	archiveEndpoint(t, h.srv, cur)
	archiveEndpoint(t, h.srv, other)

	code, body := h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"name": "Renamed", "soul_md": "new", "endpoint_id": cur.ID})
	if code != http.StatusOK || str(body, "name") != "Renamed" || str(body, "soul_md") != "new" || str(body, "endpoint_id") != cur.ID {
		t.Fatalf("edit with unchanged archived endpoint = %d %v", code, body)
	}
	// Same through the tool.
	if _, msg := h.runTool(&tomteUpdateTool{server: h.srv}, map[string]any{"tomte_id": id, "name": "Again", "endpoint_id": cur.ID}); msg != "" {
		t.Fatalf("tool edit with unchanged archived endpoint: %s", msg)
	}
	// Switching to a different archived endpoint is still a 409, and changes nothing.
	code, body = h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"name": "Nope", "endpoint_id": other.ID})
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "archived") {
		t.Fatalf("switch to archived endpoint = %d %v", code, body)
	}
	if got := h.mustTomte(id); got.Name != "Again" || got.EndpointID == nil || *got.EndpointID != cur.ID {
		t.Fatalf("refused switch changed the tomte: %+v", got)
	}
	// Creating with an archived endpoint is still refused.
	if code, _ := h.obj(http.MethodPost, "/api/v1/tomtes", map[string]any{"name": "N", "role": "r", "endpoint_id": cur.ID}); code != http.StatusConflict {
		t.Fatalf("create with archived endpoint = %d, want 409", code)
	}
}

func (h *tomteHarness) runTool(tool toolpkg.Tool, args map[string]any) (map[string]any, string) {
	return (&tomteToolEnv{h.testServer}).run(tool, args)
}

// P2-2: endpoint_id: null clears, like "" and like schedule: null.
func TestTomteToolUpdateNullEndpointClears(t *testing.T) {
	for _, key := range []string{"endpoint_id", "endpointId", "endpoint"} {
		e := newTomteToolEnv(t, nil)
		create, update, _, _, _, _, _, _ := e.tools()
		ep := e.addEndpoint("Box")
		id := str(obj(e.mustRun(create, map[string]any{"name": "N", "role": "r", "endpoint_id": ep.ID, "soul_md": "keep"}), "tomte"), "id")
		up := obj(e.mustRun(update, map[string]any{"tomte_id": id, key: nil}), "tomte")
		if up["endpoint_id"] != nil || str(up, "soul_md") != "keep" {
			t.Fatalf("%s: null did not clear only the endpoint: %v", key, up)
		}
		if st, _ := e.srv.store.GetTomte(id); st.EndpointID != nil {
			t.Fatalf("%s: stored endpoint = %v", key, *st.EndpointID)
		}
		th, _ := e.srv.store.GetThread(e.srv.store.ListTomtes()[0].ThreadID)
		if th.EndpointID != nil {
			t.Fatalf("%s: backing thread endpoint not cleared: %v", key, *th.EndpointID)
		}
	}
	if m := (&tomteUpdateTool{}).OptionalParameters()["endpoint_id"]; !strings.Contains(m, "null") {
		t.Fatalf("endpoint_id description does not mention null: %q", m)
	}
}

// P2-1: the held reason names the high-impact fields an update changes.
func TestTomteUpdateHeldReasonNamesImpactfulFields(t *testing.T) {
	_, _, reason := classify(modeStandard, tomteUpdateToolName, map[string]any{
		"tomte_id": "tomte_1_x", "autonomy_level": "trusted", "harness": "claude-code",
		"soul_md": "x", "projectIds": []any{"p1"}, "schedule": map[string]any{"type": "interval", "every_ms": 60000},
		"name": "just a rename",
	}, "/ws")
	for _, want := range []string{"tomte_1_x", "autonomy_level=trusted", "harness=claude-code", "soul_md updated", "project_ids updated", "schedule updated"} {
		if !strings.Contains(reason, want) {
			t.Errorf("reason %q missing %q", reason, want)
		}
	}
	if _, _, r := classify(modeStandard, tomteUpdateToolName, map[string]any{"tomte_id": "t1", "schedule": nil}, "/ws"); !strings.Contains(r, "schedule removed") {
		t.Errorf("schedule: null reason = %q", r)
	}
	if _, _, r := classify(modeManaged, tomteUpdateToolName, map[string]any{"tomte_id": "t1", "name": "x"}, "/ws"); r != "update tomte t1" {
		t.Errorf("plain rename reason = %q", r)
	}
}

// P1-1: a thread a Tomte launches is the Tomte acting through a deputy; it
// must carry the Tomte's scope so it cannot manage Tomtes for free.
func TestTomteAncestryFindsLaunchedAndCycleSafe(t *testing.T) {
	e := newTomteToolEnv(t, nil)
	create, _, _, _, _, _, _, _ := e.tools()
	proj := e.openProject(newCommittedRepo(t), nil)
	pid := str(proj, "id")
	tm := obj(e.mustRun(create, map[string]any{"name": "Anc", "role": "r", "project_ids": []any{pid}, "autonomy_level": "trusted"}), "tomte")
	tomteThread := str(tm, "thread_id")

	mk := func(title string, mutate func(*storepkg.Thread)) storepkg.Thread {
		th := e.createThread(pid, map[string]any{"title": title})
		got, _ := e.srv.store.GetThread(str(th, "id"))
		mutate(&got)
		if err := e.srv.store.UpdateThread(got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	l1 := mk("l1", func(th *storepkg.Thread) { th.LaunchedByThreadID = &tomteThread })
	l2 := mk("l2", func(th *storepkg.Thread) { id := l1.ID; th.LaunchedByThreadID = &id })
	pk := mk("parented", func(th *storepkg.Thread) { th.ParentThreadID = &l2.ID })
	plain := mk("plain", func(th *storepkg.Thread) {})
	for _, id := range []string{tomteThread, l1.ID, l2.ID, pk.ID} {
		got, ok := e.srv.tomteForThreadAncestry(id)
		if !ok || got.ID != str(tm, "id") {
			t.Errorf("ancestry(%s) = %v, %v; want the tomte", id, got.ID, ok)
		}
	}
	if _, ok := e.srv.tomteForThreadAncestry(plain.ID); ok {
		t.Error("a thread with no Tomte lineage was given a Tomte scope")
	}
	if _, ok := e.srv.tomteForThreadAncestry("t_missing"); ok {
		t.Error("missing thread resolved to a Tomte")
	}
	// A launch cycle between two plain threads terminates.
	a := mk("cycA", func(th *storepkg.Thread) {})
	b := mk("cycB", func(th *storepkg.Thread) { th.LaunchedByThreadID = &a.ID })
	a.LaunchedByThreadID = &b.ID
	if err := e.srv.store.UpdateThread(a); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.srv.tomteForThreadAncestry(a.ID); ok {
		t.Error("cycle resolved to a Tomte")
	}
}

// TestTomteLaunchedThreadStaysHeld is the end-to-end regression: a trusted
// (unmanaged) Tomte launches a thread into its project with an opening message;
// that thread's tomte_create is HELD (tomte.manage.self_scope), nothing is
// created until the operator decides. A thread launched by a non-Tomte thread
// is not scoped and its tomte_create runs free.
func TestTomteLaunchedThreadStaysHeld(t *testing.T) {
	createCall := scriptedReply{toolCalls: []agent.ToolCall{{
		ID: "call_tm1", Type: "function",
		Function: agent.ToolCallFunction{Name: tomteCreateToolName, Arguments: `{"name":"Spawned","role":"peer","autonomy_level":"trusted"}`},
	}}}

	// Tomte path.
	stub := newStubModel(t, 0, createCall, scriptedReply{content: "done"})
	e := newTomteToolEnv(t, func(c *Config) { c.InferenceURL = stub.base(); c.InferenceAPIKey = "k" })
	create, _, _, _, _, _, _, _ := e.tools()
	pid := str(e.openProject(newCommittedRepo(t), nil), "id")
	tm := obj(e.mustRun(create, map[string]any{"name": "Boss", "role": "r", "project_ids": []any{pid}, "autonomy_level": "trusted"}), "tomte")
	res, err := e.srv.launchTopLevelThread(context.Background(), str(tm, "thread_id"), launchThreadInput{
		Title: "deputy", ProjectID: pid, Message: "create a peer", AccessMode: modeUnmanaged,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Thread.AccessMode != modeUnmanaged {
		t.Fatalf("launched thread mode = %q, want unmanaged", res.Thread.AccessMode)
	}
	rec := waitPendingDecision(t, e.testServer, res.Thread.ID)
	if str(rec, "tool") != tomteCreateToolName || str(rec, "rule") != "tomte.manage.self_scope" {
		t.Fatalf("deputy's tomte_create = %v, want held tomte.manage.self_scope", rec)
	}
	if n := len(e.srv.store.ListTomtes()); n != 1 {
		t.Fatalf("a held tomte_create already created a Tomte (%d tomtes)", n)
	}

	// Control: a thread launched by an ordinary unmanaged thread is unscoped.
	stub2 := newStubModel(t, 0, createCall, scriptedReply{content: "done"})
	e2 := newTomteToolEnv(t, func(c *Config) { c.InferenceURL = stub2.base(); c.InferenceAPIKey = "k" })
	pid2 := str(e2.openProject(newCommittedRepo(t), nil), "id")
	caller := e2.createThread(pid2, map[string]any{"title": "plain caller"})
	cth, _ := e2.srv.store.GetThread(str(caller, "id"))
	cth.AccessMode = modeUnmanaged
	if err := e2.srv.store.UpdateThread(cth); err != nil {
		t.Fatal(err)
	}
	res2, err := e2.srv.launchTopLevelThread(context.Background(), cth.ID, launchThreadInput{
		Title: "plain child", ProjectID: pid2, Message: "create a peer", AccessMode: modeUnmanaged,
	})
	if err != nil || res2.Session == nil {
		t.Fatalf("control launch: %v %+v", err, res2)
	}
	waitTerminal(t, e2.testServer, res2.Session.ID)
	if n := len(e2.srv.store.ListTomtes()); n != 1 {
		t.Fatalf("control: unscoped unmanaged tomte_create made %d tomtes, want 1 (free)", n)
	}
}
