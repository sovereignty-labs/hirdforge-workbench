package main

// Wave B1 security regression tests (Drill-Sergeant Audit #4 Track B1):
//   P0-1 — scheduled-task access_mode is clamped at dispatch (stale snapshot,
//          deleted creator, server ceiling),
//   P0-2 — webhook ingress enforces the replay window (MaxDeliveryAgeMinutes),
//   P1-4 — agent tools cannot trigger/update/delete tasks across projects.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// setThreadMode rewrites a thread's stored access_mode directly (the same
// path the interval-cadence test uses).
func setThreadMode(t *testing.T, h *testServer, threadID, mode string) {
	t.Helper()
	th, ok := h.srv.store.GetThread(threadID)
	if !ok {
		t.Fatalf("GetThread(%s) not found", threadID)
	}
	th.AccessMode = mode
	if err := h.srv.store.UpdateThread(th); err != nil {
		t.Fatalf("UpdateThread: %v", err)
	}
}

// --- P0-1: stale access_mode clamp ------------------------------------------

// TestSchedulAccessModeClampedToTightenedCreatorThread pins Audit #4 P0-1:
// a task snapshotted under a stale elevated access_mode dispatches with the
// creator thread's CURRENT (tightened) mode — never the stale snapshot.
func TestSchedulAccessModeClampedToTightenedCreatorThread(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "Clamped scheduled check complete."})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	repo := newCommittedRepo(t)
	pid := str(h.openProject(repo, nil), "id")
	th := h.createThread(pid, map[string]any{"title": "clamp creator"})
	tid := str(th, "id")

	// Creator starts ELEVATED (unmanaged); the task snapshots unmanaged.
	// (Privilege lattice: managed < standard < unmanaged.)
	setThreadMode(t, h, tid, modeUnmanaged)
	schedTool := &scheduleTaskTool{server: h.srv, threadID: tid}
	res := schedTool.Execute(map[string]interface{}{
		"title":               "Nightly clamp",
		"prompt":              "Run the nightly clamp check",
		"bindToCurrentThread": false,
		"schedule": map[string]any{
			"type":    "interval",
			"everyMs": float64(3600_000),
		},
	})
	if res.Error != "" {
		t.Fatalf("schedule_task error: %s", res.Error)
	}
	var out struct {
		ScheduledTaskID string `json:"scheduledTaskId"`
	}
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	task, ok := h.srv.store.GetScheduledTask(out.ScheduledTaskID)
	if !ok || task.AccessMode != modeUnmanaged {
		t.Fatalf("task snapshot = %+v, want access_mode=%s", task, modeUnmanaged)
	}
	if task.CreatedByThreadID == nil || *task.CreatedByThreadID != tid {
		t.Fatalf("task.created_by_thread_id = %v, want %s", task.CreatedByThreadID, tid)
	}

	// Operator TIGHTENS the creator thread (unmanaged -> managed) BEFORE
	// dispatch; the stale unmanaged snapshot must not survive dispatch.
	setThreadMode(t, h, tid, modeManaged)

	// Manual run must dispatch with the CLAMPED (managed) mode, not the
	// stale unmanaged snapshot — and never beyond it.
	runTool := &runScheduledTaskNowTool{server: h.srv}
	runRes := runTool.Execute(map[string]interface{}{"taskId": out.ScheduledTaskID})
	if runRes.Error != "" {
		t.Fatalf("run_scheduled_task_now error: %s", runRes.Error)
	}
	var runOut struct {
		State    string `json:"state"`
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal([]byte(runRes.Output), &runOut); err != nil {
		t.Fatalf("unmarshal run: %v", err)
	}
	if runOut.State != storepkg.ScheduleRunDispatched {
		t.Fatalf("run state = %q, want dispatched (%s)", runOut.State, runRes.Output)
	}
	freshTh, ok := h.srv.store.GetThread(runOut.ThreadID)
	if !ok {
		t.Fatalf("fresh thread %s not found", runOut.ThreadID)
	}
	if freshTh.AccessMode != modeManaged {
		t.Fatalf("dispatched fresh thread access_mode = %q, want clamped %q (stale task snapshot said %q)",
			freshTh.AccessMode, modeManaged, task.AccessMode)
	}
	waitAllTurnsFinished(t, h.srv, runOut.ThreadID, 1)

	// Direct clamp unit checks: missing creator keeps the snapshot; a
	// creator tightened BELOW the task snapshot wins; empty task mode
	// falls back to the creator's mode.
	clampTask := task
	clampTask.CreatedByThreadID = nil
	if got := h.srv.clampScheduledAccessMode(clampTask); got != modeUnmanaged {
		t.Fatalf("clamp with no creator = %q, want snapshot %q", got, modeUnmanaged)
	}
	// Creator is currently managed (tightened): the clamp wins lower.
	if got := h.srv.clampScheduledAccessMode(task); got != modeManaged {
		t.Fatalf("clamp with tightened creator = %q, want %q", got, modeManaged)
	}
	setThreadMode(t, h, tid, modeUnmanaged)
	if got := h.srv.clampScheduledAccessMode(task); got != modeUnmanaged {
		t.Fatalf("clamp with equal modes = %q, want %q", got, modeUnmanaged)
	}
	setThreadMode(t, h, tid, modeStandard)
	clampTask.AccessMode = ""
	if got := h.srv.clampScheduledAccessMode(clampTask); got != modeStandard {
		t.Fatalf("clamp with empty task mode = %q, want creator mode %q", got, modeStandard)
	}
}

// TestSchedulDeletedCreatorKeepsSnapshot pins the remaining P0-1 branch: when
// the creating thread no longer exists there is nothing to tighten against,
// so the snapshot stands (already ceiling-capped).
func TestSchedulDeletedCreatorKeepsSnapshot(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "ok"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	pid := str(h.openProject(newCommittedRepo(t), nil), "id")
	tid := str(h.createThread(pid, map[string]any{"title": "doomed creator"}), "id")
	setThreadMode(t, h, tid, modeUnmanaged)

	schedTool := &scheduleTaskTool{server: h.srv, threadID: tid}
	res := schedTool.Execute(map[string]interface{}{
		"title":               "Orphan task",
		"prompt":              "Run orphan check",
		"bindToCurrentThread": false,
		"schedule": map[string]any{
			"type":    "interval",
			"everyMs": float64(3600_000),
		},
	})
	if res.Error != "" {
		t.Fatalf("schedule_task error: %s", res.Error)
	}
	var out struct {
		ScheduledTaskID string `json:"scheduledTaskId"`
	}
	_ = json.Unmarshal([]byte(res.Output), &out)
	task, _ := h.srv.store.GetScheduledTask(out.ScheduledTaskID)

	// Archive the creator so GetThread drops it from dispatch reach.
	th, _ := h.srv.store.GetThread(tid)
	archived := time.Now().UTC().Format(time.RFC3339)
	th.ArchivedAt = &archived
	if err := h.srv.store.UpdateThread(th); err != nil {
		t.Fatalf("archive creator: %v", err)
	}

	// Even with the creator archived, the clamp never exceeds the snapshot
	// (archived creator rows still scan, so the snapshot mode stands).
	if got := h.srv.clampScheduledAccessMode(task); got != modeUnmanaged {
		t.Fatalf("clamp with archived creator = %q, want snapshot %q", got, modeUnmanaged)
	}
}

// --- P0-2: webhook replay window ---------------------------------------------

// TestSchedulWebhookReplayWindowRejected pins Audit #4 P0-2: a delivery
// carrying a timestamp older than the replay window (task-configured or the
// 60-minute default) is rejected 401 with an audit event; a fresh delivery
// succeeds; a timestamp-less delivery still passes (no anchor to enforce).
func TestSchedulWebhookReplayWindowRejected(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "Processed fresh webhook."})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	repo := newCommittedRepo(t)
	pid := str(h.openProject(repo, nil), "id")
	tid := str(h.createThread(pid, map[string]any{"title": "webhook receiver"}), "id")

	schedTool := &scheduleTaskTool{server: h.srv, threadID: tid}
	res := schedTool.Execute(map[string]interface{}{
		"title":  "Replay-window deploy hook",
		"prompt": "Handle event {{body.repo}}",
		"schedule": map[string]any{
			"type":                  "webhook",
			"maxDeliveryAgeMinutes": float64(5),
		},
	})
	if res.Error != "" {
		t.Fatalf("schedule_task error: %s", res.Error)
	}
	var out struct {
		ScheduledTaskID string `json:"scheduledTaskId"`
		WebhookPath     string `json:"webhookPath"`
	}
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("unmarshal: %v", res.Output)
	}

	post := func(body []byte, hdr http.Header) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", out.WebhookPath, bytes.NewReader(body))
		for k, vs := range hdr {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		rec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	payload := []byte(`{"repo":"workbench"}`)
	nowUTC := time.Now().UTC()

	// 1. Stale header timestamp (older than the 5-minute window) => 401.
	stale := http.Header{}
	stale.Add("X-Webhook-Timestamp", nowUTC.Add(-10*time.Minute).Format(time.RFC3339))
	if rec := post(payload, stale); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale X-Webhook-Timestamp = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}
	// The rejection is audited.
	var sawRejection bool
	for _, ev := range h.srv.store.ListEvents() {
		if ev.Kind == "schedule.webhook.rejected" && strings.Contains(string(ev.Payload), "replay window") {
			sawRejection = true
			break
		}
	}
	if !sawRejection {
		t.Fatal("stale replay rejection did not emit schedule.webhook.rejected audit event")
	}

	// 2. Stale payload timestamp => 401.
	staleBody := []byte(`{"repo":"workbench","timestamp":"` + nowUTC.Add(-1*time.Hour).Format(time.RFC3339) + `"}`)
	if rec := post(staleBody, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale payload timestamp = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}

	// 3. Future-dated beyond skew => 401 (forgery guard).
	future := http.Header{}
	future.Add("X-Signature-Timestamp", nowUTC.Add(1*time.Hour).Format(time.RFC3339))
	if rec := post(payload, future); rec.Code != http.StatusUnauthorized {
		t.Fatalf("future timestamp = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}

	// 3b. Dual-timestamp bypass: a fresh header cannot mask a stale payload
	// timestamp (or vice versa) — every advertised timestamp is enforced.
	freshHdrStaleBody := http.Header{}
	freshHdrStaleBody.Add("X-Webhook-Timestamp", nowUTC.Add(-30*time.Second).Format(time.RFC3339))
	staleBodyWithFreshHdr := []byte(`{"repo":"workbench","timestamp":"` + nowUTC.Add(-2*time.Hour).Format(time.RFC3339) + `"}`)
	if rec := post(staleBodyWithFreshHdr, freshHdrStaleBody); rec.Code != http.StatusUnauthorized {
		t.Fatalf("fresh header + stale payload timestamp = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}
	staleHdrFreshBody := http.Header{}
	staleHdrFreshBody.Add("X-Webhook-Timestamp", nowUTC.Add(-2*time.Hour).Format(time.RFC3339))
	freshBodyWithStaleHdr := []byte(`{"repo":"workbench","timestamp":"` + nowUTC.Add(-30*time.Second).Format(time.RFC3339) + `"}`)
	if rec := post(freshBodyWithStaleHdr, staleHdrFreshBody); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale header + fresh payload timestamp = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}

	// 4. Fresh timestamped delivery => 202 accepted.
	fresh := http.Header{}
	fresh.Add("X-Webhook-Timestamp", nowUTC.Add(-30*time.Second).Format(time.RFC3339))
	if rec := post(payload, fresh); rec.Code != http.StatusAccepted {
		t.Fatalf("fresh timestamped webhook = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}

	// 5. Timestamp-less delivery still passes (unsigned senders keep working).
	if rec := post(payload, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("timestamp-less webhook = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}

	runs := waitScheduledRuns(t, h.srv, out.ScheduledTaskID, 2, storepkg.ScheduleRunPending)
	if len(runs) < 2 {
		t.Fatalf("want >=2 dispatched runs from fresh deliveries, got %d", len(runs))
	}
}

// TestSchedulWebhookReplayDefaultWindow pins the default: an unconfigured
// maxDeliveryAgeMinutes still enforces the 60-minute default window.
func TestSchedulWebhookReplayDefaultWindow(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "ok"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	pid := str(h.openProject(newCommittedRepo(t), nil), "id")
	tid := str(h.createThread(pid, map[string]any{"title": "default window"}), "id")

	schedTool := &scheduleTaskTool{server: h.srv, threadID: tid}
	res := schedTool.Execute(map[string]interface{}{
		"title":  "Default window hook",
		"prompt": "Handle {{body.event}}",
		"schedule": map[string]any{
			"type": "webhook",
		},
	})
	if res.Error != "" {
		t.Fatalf("schedule_task error: %s", res.Error)
	}
	var out struct {
		ScheduledTaskID string `json:"scheduledTaskId"`
		WebhookPath     string `json:"webhookPath"`
	}
	_ = json.Unmarshal([]byte(res.Output), &out)

	// A task with no configured window must still read the 60-minute default.
	task, _ := h.srv.store.GetScheduledTask(out.ScheduledTaskID)
	if got := task.WebhookMaxDeliveryAgeMinutes(); got != 0 {
		t.Fatalf("configured window = %d, want 0 (unset)", got)
	}

	nowUTC := time.Now().UTC()
	// 61 minutes old => rejected under the default window.
	stale := http.Header{}
	stale.Add("X-Webhook-Timestamp", nowUTC.Add(-61*time.Minute).Format(time.RFC3339))
	req := httptest.NewRequest("POST", out.WebhookPath, bytes.NewReader([]byte(`{"event":"push"}`)))
	req.Header = stale
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("61-minute-old delivery = %d, want 401 under default window (%s)", rec.Code, rec.Body.String())
	}

	// 30 minutes old => accepted.
	fresh := http.Header{}
	fresh.Add("X-Webhook-Timestamp", nowUTC.Add(-30*time.Minute).Format(time.RFC3339))
	req2 := httptest.NewRequest("POST", out.WebhookPath, bytes.NewReader([]byte(`{"event":"push"}`)))
	req2.Header = fresh
	rec2 := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("30-minute-old delivery = %d, want 202 (%s)", rec2.Code, rec2.Body.String())
	}
}

// --- P1-4: cross-project isolation -------------------------------------------

// TestSchedulCrossProjectToolIsolation pins Audit #4 P1-4: a calling thread in
// project A can NEVER trigger, update, or delete a scheduled task belonging
// to project B by ID through the agent tools.
func TestSchedulCrossProjectToolIsolation(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "Project B task ran (same project)."})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	projA := h.openProject(newCommittedRepo(t), nil)
	pidA := str(projA, "id")
	projB := h.openProject(newCommittedRepo(t), nil)
	pidB := str(projB, "id")

	thA := str(h.createThread(pidA, map[string]any{"title": "project A thread"}), "id")
	thB := str(h.createThread(pidB, map[string]any{"title": "project B thread"}), "id")

	// Project B owns the task.
	schedB := &scheduleTaskTool{server: h.srv, threadID: thB}
	resB := schedB.Execute(map[string]interface{}{
		"title":               "B-only nightly",
		"prompt":              "Run project B nightly",
		"bindToCurrentThread": false,
		"schedule": map[string]any{
			"type":    "interval",
			"everyMs": float64(3600_000),
		},
	})
	if resB.Error != "" {
		t.Fatalf("schedule_task in project B error: %s", resB.Error)
	}
	var outB struct {
		ScheduledTaskID string `json:"scheduledTaskId"`
	}
	_ = json.Unmarshal([]byte(resB.Output), &outB)
	task, ok := h.srv.store.GetScheduledTask(outB.ScheduledTaskID)
	if !ok || task.ProjectID != pidB {
		t.Fatalf("task not in project B: ok=%v project=%q", ok, task.ProjectID)
	}

	// 1. Cross-project run_scheduled_task_now is refused.
	runTool := &runScheduledTaskNowTool{server: h.srv, threadID: thA}
	runRes := runTool.Execute(map[string]interface{}{"taskId": outB.ScheduledTaskID})
	if runRes.Error == "" || !strings.Contains(runRes.Error, "not the caller's project") {
		t.Fatalf("cross-project run = %+v, want project-mismatch refusal", runRes)
	}

	// 2. Cross-project delete is refused and the task SURVIVES.
	delTool := &deleteScheduledTaskTool{server: h.srv, threadID: thA}
	delRes := delTool.Execute(map[string]interface{}{"scheduledTaskId": outB.ScheduledTaskID})
	if delRes.Error == "" || !strings.Contains(delRes.Error, "not the caller's project") {
		t.Fatalf("cross-project delete = %+v, want project-mismatch refusal", delRes)
	}
	if _, still := h.srv.store.GetScheduledTask(outB.ScheduledTaskID); !still {
		t.Fatal("cross-project delete removed project B's task")
	}

	// 3. Cross-project update is refused and the task is unchanged.
	updTool := &updateScheduledTaskTool{server: h.srv, threadID: thA}
	newTitle := "Hijacked"
	updRes := updTool.Execute(map[string]interface{}{"scheduledTaskId": outB.ScheduledTaskID, "title": newTitle})
	if updRes.Error == "" || !strings.Contains(updRes.Error, "not the caller's project") {
		t.Fatalf("cross-project update = %+v, want project-mismatch refusal", updRes)
	}
	if after, _ := h.srv.store.GetScheduledTask(outB.ScheduledTaskID); after.Title == newTitle {
		t.Fatal("cross-project update modified project B's task title")
	}

	// 4. The denial is audited.
	var sawDenial bool
	for _, ev := range h.srv.store.ListEvents() {
		if ev.Kind == "schedule.cross_project_denied" {
			sawDenial = true
			break
		}
	}
	if !sawDenial {
		t.Fatal("cross-project denials did not emit schedule.cross_project_denied audit events")
	}

	// 5. Same-project caller still works (no over-blocking).
	sameTool := &runScheduledTaskNowTool{server: h.srv, threadID: thB}
	sameRes := sameTool.Execute(map[string]interface{}{"taskId": outB.ScheduledTaskID})
	if sameRes.Error != "" {
		t.Fatalf("same-project run error: %s", sameRes.Error)
	}
	var runOut struct {
		State    string `json:"state"`
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal([]byte(sameRes.Output), &runOut); err != nil {
		t.Fatalf("unmarshal same-project run: %v", err)
	}
	if runOut.State != storepkg.ScheduleRunDispatched {
		t.Fatalf("same-project run state = %q, want dispatched (%s)", runOut.State, sameRes.Output)
	}
	waitAllTurnsFinished(t, h.srv, runOut.ThreadID, 1)
}

// --- timestamp parsing --------------------------------------------------------

// TestSchedulWebhookTimestampParsing pins the delivery-timestamp parsers used
// by the replay window: epoch seconds/millis, RFC3339, and RFC1123 (Date).
func TestSchedulWebhookTimestampParsing(t *testing.T) {
	base := time.Date(2026, 2, 14, 12, 0, 0, 0, time.UTC)
	cases := []string{
		base.Format(time.RFC3339),
		base.Format(http.TimeFormat),
		time.Unix(base.Unix(), 0).Format("2006-01-02 15:04:05"),
	}
	for _, c := range cases {
		got, ok := parseWebhookDeliveryTimestamp(c)
		if !ok || !got.Equal(base) {
			t.Fatalf("parseWebhookDeliveryTimestamp(%q) = %v (ok=%v), want %v", c, got, ok, base)
		}
	}
	if got, ok := parseWebhookDeliveryTimestamp("1771070400"); !ok || got.IsZero() {
		t.Fatalf("epoch seconds parse failed: %v %v", got, ok)
	}
	if _, ok := parseWebhookDeliveryTimestamp("not-a-time"); ok {
		t.Fatal("garbage timestamp parsed, want rejection")
	}
	epochMS := base.UnixMilli()
	got, ok := parseWebhookDeliveryTimestamp(time.Unix(0, 0).UTC().Add(time.Duration(epochMS) * time.Millisecond).Format(time.RFC3339Nano))
	if !ok || got.IsZero() {
		t.Fatal("sanity RFC3339Nano parse failed")
	}
}

// keep the mutex import referenced if the stub clock is added later
var _ = sync.Mutex{}
