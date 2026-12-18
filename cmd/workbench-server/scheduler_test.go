package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

func computeTestHMAC(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func waitScheduledRuns(t *testing.T, srv *Server, taskID string, wantCount int, wantState string) []storepkg.ScheduledTaskRun {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		runs := srv.store.ListScheduledTaskRuns(taskID, 50)
		if len(runs) >= wantCount {
			if wantState == "" || runs[0].State == wantState {
				return runs
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("task %s runs did not reach count=%d state=%q (got %+v)", taskID, wantCount, wantState, srv.store.ListScheduledTaskRuns(taskID, 50))
	return nil
}

// TestScheduleFixedTimeAndTemplateEngine validates wall-clock fixed_time math
// across day/week boundaries, raw secret refusal, and single-pass webhook
// template substitution with credential redaction.
func TestScheduleFixedTimeAndTemplateEngine(t *testing.T) {
	// 1. fixed_time across day & week boundaries in UTC.
	// 2026-11-20 is a Friday (weekday 5). Next Monday (1) at 09:30 UTC is 2026-11-23T09:30:00Z.
	spec, err := parseScheduleSpec(map[string]any{
		"type":      "fixed_time",
		"timeOfDay": "09:30",
		"weekdays":  []int{1, 3, 5}, // Mon, Wed, Fri
		"timezone":  "UTC",
	}, 60_000)
	if err != nil {
		t.Fatalf("parseScheduleSpec fixed_time: %v", err)
	}
	friLate := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	next, err := computeNextRun(spec, friLate)
	if err != nil {
		t.Fatalf("computeNextRun: %v", err)
	}
	want := time.Date(2026, 11, 23, 9, 30, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Fatalf("next = %s, want %s", next.Format(time.RFC3339), want.Format(time.RFC3339))
	}

	// Same day earlier than 09:30 picks today's 09:30.
	friEarly := time.Date(2026, 11, 20, 8, 15, 0, 0, time.UTC)
	next2, err := computeNextRun(spec, friEarly)
	if err != nil || !next2.Equal(time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)) {
		t.Fatalf("same-day next = %s (%v)", next2, err)
	}

	// Multi-time daily schedule: normalizeFixedTimes dedups and sorts, and
	// computeNextRun walks every time before rolling to the next day.
	mspec, err := parseScheduleSpec(map[string]any{
		"type":       "fixed_time",
		"timesOfDay": []any{"16:00", "07:30", "07:30"},
		"timezone":   "UTC",
	}, 60_000)
	if err != nil {
		t.Fatalf("parseScheduleSpec multi-time: %v", err)
	}
	if got := strings.Join(mspec.TimesOfDay, ","); got != "07:30,16:00" {
		t.Fatalf("times normalized to %q, want 07:30,16:00", got)
	}
	if mspec.TimeOfDay != "07:30" {
		t.Fatalf("backward-compat timeOfDay = %q, want 07:30", mspec.TimeOfDay)
	}
	// 06:00 → today 07:30.
	at06 := time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC)
	if next, err := computeNextRun(mspec, at06); err != nil || !next.Equal(time.Date(2026, 11, 20, 7, 30, 0, 0, time.UTC)) {
		t.Fatalf("06:00 next = %s (%v)", next, err)
	}
	// Exactly 07:30 → today 16:00 (strictly after now).
	at0730 := time.Date(2026, 11, 20, 7, 30, 0, 0, time.UTC)
	if next, err := computeNextRun(mspec, at0730); err != nil || !next.Equal(time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC)) {
		t.Fatalf("07:30 next = %s (%v)", next, err)
	}
	// 07:31 → today 16:00.
	at0731 := time.Date(2026, 11, 20, 7, 31, 0, 0, time.UTC)
	if next, err := computeNextRun(mspec, at0731); err != nil || !next.Equal(time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC)) {
		t.Fatalf("07:31 next = %s (%v)", next, err)
	}
	// 16:01 → tomorrow 07:30.
	at1601 := time.Date(2026, 11, 20, 16, 1, 0, 0, time.UTC)
	if next, err := computeNextRun(mspec, at1601); err != nil || !next.Equal(time.Date(2026, 11, 21, 7, 30, 0, 0, time.UTC)) {
		t.Fatalf("16:01 next = %s (%v)", next, err)
	}

	// Multi-time with weekday restriction rolls to the next allowed day.
	// 2026-11-20 is a Friday (5); allow only Mon (1).
	wspec, err := parseScheduleSpec(map[string]any{
		"type":       "fixed_time",
		"timesOfDay": []any{"16:00", "07:30"},
		"weekdays":   []int{1},
		"timezone":   "UTC",
	}, 60_000)
	if err != nil {
		t.Fatalf("parseScheduleSpec weekday multi: %v", err)
	}
	if next, err := computeNextRun(wspec, time.Date(2026, 11, 20, 16, 1, 0, 0, time.UTC)); err != nil || !next.Equal(time.Date(2026, 11, 23, 7, 30, 0, 0, time.UTC)) {
		t.Fatalf("Friday 16:01 next = %s (%v)", next, err)
	}
	if next, err := computeNextRun(wspec, time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)); err != nil || !next.Equal(time.Date(2026, 11, 23, 16, 0, 0, 0, time.UTC)) {
		t.Fatalf("Monday 08:00 next = %s (%v)", next, err)
	}

	// Invalid and oversized times_of_day are refused.
	if _, err := parseScheduleSpec(map[string]any{
		"type": "fixed_time", "timesOfDay": []any{"7:30"},
	}, 60_000); err == nil {
		t.Fatal("expected refusal of non-padded HH:MM")
	}
	if _, err := parseScheduleSpec(map[string]any{
		"type": "fixed_time", "timesOfDay": []any{"24:00"},
	}, 60_000); err == nil {
		t.Fatal("expected refusal of 24:00")
	}
	many := make([]any, 0, 13)
	for h := 0; h < 13; h++ {
		many = append(many, fmt.Sprintf("%02d:00", h))
	}
	if _, err := parseScheduleSpec(map[string]any{
		"type": "fixed_time", "timesOfDay": many,
	}, 60_000); err == nil || !strings.Contains(err.Error(), "12") {
		t.Fatalf("expected >12-times refusal, got %v", err)
	}
	if _, err := parseScheduleSpec(map[string]any{
		"type": "fixed_time",
	}, 60_000); err == nil {
		t.Fatal("expected refusal when neither timeOfDay nor timesOfDay is set")
	}

	// timeOfDay alone still works and normalizes to a single-element list.
	one, err := parseScheduleSpec(map[string]any{
		"type": "fixed_time", "timeOfDay": "05:45",
	}, 60_000)
	if err != nil || strings.Join(one.TimesOfDay, ",") != "05:45" || one.TimeOfDay != "05:45" {
		t.Fatalf("single-time normalize: %+v (%v)", one, err)
	}

	// 2. Raw signature.secret MUST be refused loudly (D15 / D44 §7.4).
	if _, err := parseScheduleSpec(map[string]any{
		"type": "webhook",
		"signature": map[string]any{
			"header":   "X-Hub-Signature-256",
			"encoding": "hex",
			"prefix":   "sha256=",
			"secret":   "plaintext-forbidden",
		},
	}, 60_000); err == nil || !strings.Contains(err.Error(), "secretRef") {
		t.Fatalf("expected loud refusal of raw signature.secret, got %v", err)
	}

	// 3. Single-pass template engine + credential redaction + injection resistance.
	hdrs := http.Header{}
	hdrs.Set("X-GitHub-Event", "push")
	hdrs.Set("Authorization", "Bearer super-secret-auth")
	hdrs.Set("Cookie", "sid=secret-cookie")
	hdrs.Set("X-Api-Key", "api-secret-key")
	hdrs.Set("X-Hub-Signature-256", "sha256=deadbeef")
	hdrs.Set("X-Custom-Token", "tok-123")

	body := []byte(`{"repo":{"name":"workbench"},"commits":[{"msg":"fix {{headers.x-github-event}}"}]}`)
	rendered := renderWebhookPrompt(
		"event={{headers.x-github-event}} repo={{body.repo.name}} msg={{body.commits.0.msg}} env={{query.env}} auth={{headers.authorization}} sig={{headers.x-hub-signature-256}} tok={{headers.x-custom-token}}",
		webhookTemplateContext{
			Method:          "POST",
			Path:            "/webhooks/[redacted]",
			Query:           url.Values{"env": {"prod"}},
			Headers:         hdrs,
			Body:            body,
			SignatureHeader: "X-Hub-Signature-256",
		},
	)
	if !strings.Contains(rendered, "event=push") || !strings.Contains(rendered, "repo=workbench") || !strings.Contains(rendered, "env=prod") {
		t.Fatalf("unexpected rendered prompt: %s", rendered)
	}
	// Single-pass guarantee: literal {{headers.x-github-event}} inside body was NOT expanded!
	if !strings.Contains(rendered, "msg=fix {{headers.x-github-event}}") {
		t.Fatalf("template injection detected (value was re-expanded): %s", rendered)
	}
	// Sensitive headers redacted to [redacted] and zero secret header values present.
	for _, forbidden := range []string{"super-secret-auth", "secret-cookie", "api-secret-key", "deadbeef", "tok-123"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("sensitive header value %q leaked into rendered prompt: %s", forbidden, rendered)
		}
	}
	if !strings.Contains(rendered, "auth=[redacted]") || !strings.Contains(rendered, "sig=[redacted]") || !strings.Contains(rendered, "tok=[redacted]") {
		t.Fatalf("expected [redacted] placeholders: %s", rendered)
	}
}

// TestScheduleIntervalCadenceAndBindVsFreshThread verifies interval dispatch
// advancing next_run_at on a bound thread AND fresh-thread creation inheriting
// snapshotted selectors & access_mode without privilege escalation.
func TestScheduleIntervalCadenceAndBindVsFreshThread(t *testing.T) {
	stub := newStubModel(t, 0,
		scriptedReply{content: "Scheduled check 1 complete."},
		scriptedReply{content: "Fresh thread check complete."},
	)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	var clkMu sync.Mutex
	curTime := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	h.srv.scheduler.now = func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curTime
	}

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, map[string]any{"title": "bound schedule thread"})
	tid := str(th, "id")

	// Set non-default access_mode ('managed') on calling thread to verify fresh
	// thread inherits it without escalation.
	loadedTh, _ := h.srv.store.GetThread(tid)
	loadedTh.AccessMode = modeManaged
	if err := h.srv.store.UpdateThread(loadedTh); err != nil {
		t.Fatalf("UpdateThread: %v", err)
	}

	// kind is NOT droppable: even alongside droppable empty keys it rides
	// through nbrDropEmptyThreadKeys verbatim (Backend PR A).
	slimmed := string(nbrDropEmptyThreadKeys([]byte(`[{"id":"t1","kind":"scheduled","updated_at":""}]`)))
	if !strings.Contains(slimmed, `"kind":"scheduled"`) {
		t.Fatalf("nbrDropEmptyThreadKeys dropped a non-empty kind: %s", slimmed)
	}

	// 1. Bound interval task via schedule_task tool.
	schedTool := &scheduleTaskTool{server: h.srv, threadID: tid}
	res := schedTool.Execute(map[string]interface{}{
		"title":  "CI Watch",
		"prompt": "Check CI status",
		"schedule": map[string]any{
			"type":    "interval",
			"everyMs": float64(60_000),
		},
		"clientRequestId": "cid-ci-1",
	})
	if res.Error != "" {
		t.Fatalf("schedule_task error: %s", res.Error)
	}
	var out struct {
		ScheduledTaskID string `json:"scheduledTaskId"`
		NextRunAt       string `json:"nextRunAt"`
	}
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("unmarshal schedule_task output: %v", err)
	}
	if out.NextRunAt != "2026-11-21T10:01:00Z" {
		t.Fatalf("initial nextRunAt = %s, want 2026-11-21T10:01:00Z", out.NextRunAt)
	}

	// Advance clock by 60s and tick scheduler.
	clkMu.Lock()
	curTime = curTime.Add(60 * time.Second)
	clkMu.Unlock()
	h.srv.processDueScheduledTasks(h.srv.bgContext())

	runs := waitScheduledRuns(t, h.srv, out.ScheduledTaskID, 1, storepkg.ScheduleRunDispatched)
	if runs[0].ThreadID == nil || *runs[0].ThreadID != tid {
		t.Fatalf("bound run thread_id = %v, want %s", runs[0].ThreadID, tid)
	}
	waitAllTurnsFinished(t, h.srv, tid, 1)

	gotTask, _ := h.srv.store.GetScheduledTask(out.ScheduledTaskID)
	if gotTask.NextRunAt == nil || *gotTask.NextRunAt != "2026-11-21T10:02:00Z" || gotTask.RunCount != 1 {
		t.Fatalf("task after tick: next=%v count=%d", gotTask.NextRunAt, gotTask.RunCount)
	}

	// 2. Fresh-thread task: CreateScheduledThread wins over the defaulted
	// bind — the task is bound up front to its own kind="scheduled" thread.
	res2 := schedTool.Execute(map[string]interface{}{
		"title":                 "Nightly Audit",
		"prompt":                "Audit dependencies",
		"createScheduledThread": true,
		"schedule": map[string]any{
			"type":    "interval",
			"everyMs": float64(3600_000),
		},
	})
	if res2.Error != "" {
		t.Fatalf("schedule_task 2 error: %s", res2.Error)
	}
	var out2 struct {
		ScheduledTaskID string `json:"scheduledTaskId"`
	}
	_ = json.Unmarshal([]byte(res2.Output), &out2)

	runTool := &runScheduledTaskNowTool{server: h.srv, threadID: tid}
	runRes := runTool.Execute(map[string]interface{}{"taskId": out2.ScheduledTaskID})
	if runRes.Error != "" {
		t.Fatalf("run_scheduled_task_now error: %s", runRes.Error)
	}
	var runOut struct {
		State    string `json:"state"`
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
	}
	_ = json.Unmarshal([]byte(runRes.Output), &runOut)
	if runOut.State != storepkg.ScheduleRunDispatched || runOut.ThreadID == "" || runOut.ThreadID == tid {
		t.Fatalf("expected dedicated thread dispatch, got %+v", runOut)
	}
	freshTh, ok := h.srv.store.GetThread(runOut.ThreadID)
	if !ok {
		t.Fatalf("fresh thread %s missing from store", runOut.ThreadID)
	}
	// Dedicated scheduled runs land on kind="scheduled" threads (Backend PR A);
	// access_mode is inherited without escalation.
	if freshTh.Kind != storepkg.ThreadKindScheduled {
		t.Fatalf("dedicated scheduled thread kind = %q, want %q", freshTh.Kind, storepkg.ThreadKindScheduled)
	}
	if freshTh.AccessMode != modeStandard {
		t.Fatalf("dedicated thread must dispatch at standard (server-default task mode), got %s", freshTh.AccessMode)
	}
	gotTask2, _ := h.srv.store.GetScheduledTask(out2.ScheduledTaskID)
	if gotTask2.BoundThreadID == nil || *gotTask2.BoundThreadID != runOut.ThreadID || !gotTask2.BindToCurrentThread {
		t.Fatalf("dedicated task not bound to its scheduled thread: %+v", gotTask2)
	}
	// kind survives the project thread-list wire (reqJSONArray is the wire
	// body: a bare array).
	listCode, listArr := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads")
	if listCode != http.StatusOK {
		t.Fatalf("list threads = %d", listCode)
	}
	var found bool
	for _, th := range listArr {
		if str(th, "id") == runOut.ThreadID {
			found = true
			if str(th, "kind") != storepkg.ThreadKindScheduled {
				t.Fatalf("list threads kind = %q, want scheduled", str(th, "kind"))
			}
		}
	}
	if !found {
		t.Fatal("dedicated scheduled thread missing from project thread list")
	}
	waitAllTurnsFinished(t, h.srv, runOut.ThreadID, 1)
}

// TestScheduleWebhookSignedWithP14SecretRefAndZeroLeakage proves the full
// P14 -> P13 secretRef handoff, HMAC verification, external /webhooks/{token}
// auth isolation, rate limiting, payload size cap, keychain deletion, and
// zero-leakage scan across SQLite.
func TestScheduleWebhookSignedWithP14SecretRefAndZeroLeakage(t *testing.T) {
	signingSecret := strings.Join([]string{"test", "webhook", "signing", "sentinel"}, "-")
	const bearerTok = "operator-bearer-token-9999999999"

	stub := newStubModel(t, 0, scriptedReply{content: "Processed signed webhook."})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.Token = bearerTok
		cfg.PublicURL = "https://wb.example.lan"
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	kc := newSyncKeychain()
	h.srv.keychain = kc

	repo := newCommittedRepo(t)
	// Use authenticated requests since cfg.Token is set.
	code, proj := h.reqJSONAuth("POST", "/api/v1/projects", map[string]any{"path": repo}, bearerTok)
	if code != http.StatusCreated {
		t.Fatalf("create project = %d: %v", code, proj)
	}
	pid := str(proj, "id")
	code, th := h.reqJSONAuth("POST", "/api/v1/projects/"+pid+"/threads", map[string]any{"title": "webhook thread"}, bearerTok)
	if code != http.StatusCreated {
		t.Fatalf("create thread = %d: %v", code, th)
	}
	tid := str(th, "id")

	// Step 1: Obtain one-time secretRef via P14 request_secret + submit.
	srDone := make(chan secretResolution, 1)
	go func() {
		res, err := h.srv.requestSecret(context.Background(), tid, "", requestSecretInput{
			Label:  "Webhook HMAC Secret",
			Reason: "Verify inbound webhook payloads",
		})
		if err != nil {
			t.Errorf("requestSecret: %v", err)
			return
		}
		srDone <- res
	}()
	pending := waitPendingSecretReq(t, h.srv, tid, 1)
	if _, _, err := h.srv.submitSecretRequest(tid, pending[0].ID, signingSecret); err != nil {
		t.Fatalf("submitSecretRequest: %v", err)
	}
	sr := <-srDone

	// Step 2: Create signed webhook via schedule_task consuming secretRef.
	schedTool := &scheduleTaskTool{server: h.srv, threadID: tid}
	res := schedTool.Execute(map[string]interface{}{
		"title":  "Signed Deploy Hook",
		"prompt": "Deploy {{body.repo}} from {{headers.x-event}} (auth={{headers.authorization}})",
		"schedule": map[string]any{
			"type": "webhook",
			"signature": map[string]any{
				"header":    "X-Hub-Signature-256",
				"encoding":  "hex",
				"prefix":    "sha256=",
				"secretRef": sr.SecretRef,
			},
		},
	})
	if res.Error != "" {
		t.Fatalf("schedule_task signed webhook error: %s", res.Error)
	}
	var out struct {
		ScheduledTaskID     string `json:"scheduledTaskId"`
		WebhookPath         string `json:"webhookPath"`
		WebhookURL          string `json:"webhookUrl"`
		SignatureConfigured bool   `json:"signatureConfigured"`
	}
	_ = json.Unmarshal([]byte(res.Output), &out)
	if !out.SignatureConfigured || !strings.HasPrefix(out.WebhookPath, "/webhooks/") || out.WebhookURL != "https://wb.example.lan"+out.WebhookPath {
		t.Fatalf("unexpected webhook creation output: %+v", out)
	}
	rawToken := strings.TrimPrefix(out.WebhookPath, "/webhooks/")

	// Confirm P14 secretRef was deleted and moved to webhook/<taskID> in keychain.
	if kc.has(secretKeychainPrefix + sr.SecretRef) {
		t.Fatal("one-time secretRef slot must be deleted after consumption")
	}
	if !kc.has(schedKeychainPrefix + out.ScheduledTaskID) {
		t.Fatal("webhook signing secret must be stored under webhook/<taskID>")
	}

	// Reusing the same secretRef fails loudly.
	resDup := schedTool.Execute(map[string]interface{}{
		"prompt": "Reuse attempt",
		"schedule": map[string]any{
			"type": "webhook",
			"signature": map[string]any{
				"header":    "X-Hub-Signature-256",
				"encoding":  "hex",
				"secretRef": sr.SecretRef,
			},
		},
	})
	if resDup.Error == "" || !strings.Contains(resDup.Error, "already consumed") {
		t.Fatalf("expected already-consumed error on secretRef reuse, got %+v", resDup)
	}

	// Step 3: Invalid HMAC rejected 401 (no operator bearer token sent).
	payload := []byte(`{"repo":"workbench"}`)
	badReq := httptest.NewRequest("POST", out.WebhookPath, bytes.NewReader(payload))
	badReq.Header.Set("X-Hub-Signature-256", "sha256=0000000000000000000000000000000000000000000000000000000000000000")
	badRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("bad HMAC = %d, want 401 (%s)", badRec.Code, badRec.Body.String())
	}

	// Step 4: Oversized payload (> 256 KiB) rejected 413.
	bigBody := bytes.Repeat([]byte("x"), schedWebhookMaxBodyBytes+10)
	bigReq := httptest.NewRequest("POST", out.WebhookPath, bytes.NewReader(bigBody))
	bigRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(bigRec, bigReq)
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized webhook = %d, want 413", bigRec.Code)
	}

	// Step 5: Valid HMAC (NO operator bearer token!) returns 202 and dispatches turn.
	goodReq := httptest.NewRequest("POST", out.WebhookPath, bytes.NewReader(payload))
	goodReq.Header.Set("X-Hub-Signature-256", computeTestHMAC(signingSecret, payload))
	goodReq.Header.Set("X-Event", "release")
	goodReq.Header.Set("Authorization", "Bearer external-caller-secret")
	goodRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusAccepted {
		t.Fatalf("valid HMAC webhook = %d, want 202 (%s)", goodRec.Code, goodRec.Body.String())
	}

	runs := waitScheduledRuns(t, h.srv, out.ScheduledTaskID, 1, storepkg.ScheduleRunDispatched)
	if !strings.Contains(runs[0].RenderedPrompt, "Deploy workbench from release (auth=[redacted])") {
		t.Fatalf("rendered prompt mismatch: %q", runs[0].RenderedPrompt)
	}
	waitAllTurnsFinished(t, h.srv, tid, 1)

	// Step 6: Rate limit enforcement (set limit=2 for fast check; we already used 2 above).
	h.srv.scheduler.rateLimit = 2
	rlReq := httptest.NewRequest("POST", out.WebhookPath, bytes.NewReader(payload))
	rlReq.Header.Set("X-Hub-Signature-256", computeTestHMAC(signingSecret, payload))
	rlRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rlRec, rlReq)
	if rlRec.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited webhook = %d, want 429", rlRec.Code)
	}

	// Step 7: Zero-leakage scan across SQLite for BOTH signingSecret AND rawToken!
	dbPath := filepath.Join(h.srv.DataDir(), "state.sqlite")
	rawDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	defer rawDB.Close()

	for _, tbl := range []string{"scheduled_tasks", "scheduled_task_runs", "events", "messages", "secret_requests", "secret_refs"} {
		rows, err := rawDB.Query("SELECT * FROM " + tbl)
		if err != nil {
			t.Fatalf("scan %s: %v", tbl, err)
		}
		cols, _ := rows.Columns()
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			_ = rows.Scan(ptrs...)
			for i, v := range vals {
				var s string
				switch x := v.(type) {
				case string:
					s = x
				case []byte:
					s = string(x)
				}
				if strings.Contains(s, signingSecret) {
					t.Fatalf("ZERO-LEAKAGE VIOLATION: signingSecret found in %s.%s", tbl, cols[i])
				}
				if strings.Contains(s, rawToken) {
					t.Fatalf("ZERO-LEAKAGE VIOLATION: raw webhook token found in %s.%s", tbl, cols[i])
				}
			}
		}
		rows.Close()
	}

	// Step 8: Deleting task deletes keychain secret and returns 404 on webhook.
	delTool := &deleteScheduledTaskTool{server: h.srv}
	if dr := delTool.Execute(map[string]interface{}{"scheduledTaskId": out.ScheduledTaskID}); dr.Error != "" {
		t.Fatalf("delete_scheduled_task error: %s", dr.Error)
	}
	if kc.has(schedKeychainPrefix + out.ScheduledTaskID) {
		t.Fatal("deleting webhook task must remove signing secret from keychain")
	}
	afterDelReq := httptest.NewRequest("POST", out.WebhookPath, bytes.NewReader(payload))
	afterDelRec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(afterDelRec, afterDelReq)
	if afterDelRec.Code != http.StatusNotFound {
		t.Fatalf("webhook after delete = %d, want 404", afterDelRec.Code)
	}
}

// TestScheduleBusyOverlapAndOfflineBootRecovery validates:
//   - Busy bound thread skips timer ticks, enqueues webhook/manual runs (D44 §7.5)
//   - Boot recovery advances overdue tasks strictly into the future with 0 catch-up (D44 §7.1)
func TestScheduleBusyOverlapAndOfflineBootRecovery(t *testing.T) {
	// Block on request #1 until we explicitly release it so the bound thread is
	// deterministically busy during both overlap assertions.
	stub := newStubModel(t, 1,
		scriptedReply{content: "Done with first turn."},
		scriptedReply{content: "Done after enqueue."},
	)
	released := false
	defer func() {
		if !released {
			close(stub.release)
		}
	}()
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	nowT := time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC)
	h.srv.scheduler.now = func() time.Time { return nowT }

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, map[string]any{"title": "overlap thread"})
	tid := str(th, "id")

	// 1. Offline boot recovery: overdue task from 5 hours ago advances to future with 0 runs.
	pastSlot := nowT.Add(-5 * time.Hour).Format(time.RFC3339)
	overdue, _, err := h.srv.store.CreateScheduledTask(storepkg.ScheduledTask{
		ProjectID:           pid,
		BoundThreadID:       &tid,
		BindToCurrentThread: true,
		Title:               "Overdue Check",
		Prompt:              "Check health",
		ScheduleType:        storepkg.ScheduleTypeInterval,
		ScheduleJSON:        `{"type":"interval","everyMs":300000}`,
		Enabled:             true,
		AccessMode:          modeStandard,
		HarnessID:           "native",
		NextRunAt:           &pastSlot,
	})
	if err != nil {
		t.Fatalf("create overdue task: %v", err)
	}
	h.srv.recoverScheduledTasks()
	gotOverdue, _ := h.srv.store.GetScheduledTask(overdue.ID)
	if gotOverdue.NextRunAt == nil || *gotOverdue.NextRunAt != "2026-11-21T14:05:00Z" {
		t.Fatalf("overdue next_run_at after boot = %v, want 2026-11-21T14:05:00Z", gotOverdue.NextRunAt)
	}
	if runs := h.srv.store.ListScheduledTaskRuns(overdue.ID, 10); len(runs) != 0 {
		t.Fatalf("expected 0 catch-up runs on boot (D44 §7.1), got %d", len(runs))
	}

	// 2. Start a running turn on the bound thread and hold it open via stub.release.
	if _, err := h.srv.startTurn(context.Background(), tid, "busy work", "", "", nil); err != nil {
		t.Fatalf("startTurn: %v", err)
	}
	runningTID, _, live := h.srv.runningTurn(tid)
	if !live || runningTID == "" {
		t.Fatalf("expected live running turn on %s", tid)
	}

	// Timer run on busy bound thread MUST be skipped.
	timerRun, _, _ := h.srv.store.CreateScheduledTaskRun(storepkg.ScheduledTaskRun{
		TaskID: overdue.ID, ProjectID: pid, Trigger: storepkg.ScheduleTriggerInterval,
		DedupeKey: "timer:busy-1", State: storepkg.ScheduleRunPending, RenderedPrompt: "timer check",
	})
	timerRes := h.srv.dispatchScheduledRun(context.Background(), gotOverdue, timerRun)
	if timerRes.State != storepkg.ScheduleRunSkipped || timerRes.Error == nil || *timerRes.Error != "bound thread busy" {
		t.Fatalf("timer on busy thread = %+v, want skipped (bound thread busy)", timerRes)
	}

	// Webhook run on busy bound thread MUST enqueue onto the running turn.
	whRun, _, _ := h.srv.store.CreateScheduledTaskRun(storepkg.ScheduledTaskRun{
		TaskID: overdue.ID, ProjectID: pid, Trigger: storepkg.ScheduleTriggerWebhook,
		DedupeKey: "webhook:busy-1", State: storepkg.ScheduleRunPending, RenderedPrompt: "urgent webhook payload",
	})
	whRes := h.srv.dispatchScheduledRun(context.Background(), gotOverdue, whRun)
	if whRes.State != storepkg.ScheduleRunDispatched || whRes.TurnID == nil || *whRes.TurnID != runningTID {
		t.Fatalf("webhook on busy thread = %+v, want dispatched enqueued on turn %s", whRes, runningTID)
	}

	released = true
	close(stub.release)
	waitAllTurnsFinished(t, h.srv, tid, 1)
}

func TestSchedulePolicyCapsAndPublicURLNotice(t *testing.T) {
	// Policy matrix (D44 §5, §7.6).
	for _, mode := range []string{modeStandard, modeManaged, modeUnmanaged} {
		tier, _, _ := classify(mode, listScheduledTasksToolName, nil, "/tmp")
		if tier != tierFree {
			t.Fatalf("list_scheduled_tasks in %s = %s, want free", mode, tier)
		}
	}
	for _, toolName := range []string{scheduleTaskToolName, updateScheduledTaskToolName, deleteScheduledTaskToolName, runScheduledTaskNowToolName} {
		for _, mode := range []string{modeStandard, modeManaged} {
			if tier, _, _ := classify(mode, toolName, nil, "/tmp"); tier != tierHeld {
				t.Fatalf("%s in %s = %s, want held", toolName, mode, tier)
			}
		}
		if tier, _, _ := classify(modeUnmanaged, toolName, nil, "/tmp"); tier != tierFree {
			t.Fatalf("%s in unmanaged = %s, want free", toolName, tier)
		}
	}

	// PublicURL unset -> webhookUrl omitted + loud notice; project cap = 20.
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, map[string]any{"title": "caps"})
	tid := str(th, "id")

	res, err := h.srv.createScheduledTask(context.Background(), createScheduledTaskInput{
		ProjectID:       pid,
		CallingThreadID: tid,
		Prompt:          "Webhook without PublicURL",
		Schedule:        map[string]any{"type": "webhook"},
	})
	if err != nil {
		t.Fatalf("create webhook without PublicURL: %v", err)
	}
	if res.WebhookURL != "" || res.Notice == "" || !strings.Contains(res.Notice, "HIRDFORGE_WORKBENCH_PUBLIC_URL") {
		t.Fatalf("expected omitted webhookUrl + loud PublicURL notice, got url=%q notice=%q", res.WebhookURL, res.Notice)
	}

	// Fill up to 20 tasks in project; 21st must fail with Conflict.
	for i := 1; i < schedMaxPerProject; i++ {
		_, err := h.srv.createScheduledTask(context.Background(), createScheduledTaskInput{
			ProjectID:       pid,
			CallingThreadID: tid,
			Prompt:          "Task",
			Schedule:        map[string]any{"type": "interval", "everyMs": 60_000},
		})
		if err != nil {
			t.Fatalf("create task %d: %v", i, err)
		}
	}
	if _, err := h.srv.createScheduledTask(context.Background(), createScheduledTaskInput{
		ProjectID:       pid,
		CallingThreadID: tid,
		Prompt:          "21st task",
		Schedule:        map[string]any{"type": "interval", "everyMs": 60_000},
	}); err == nil || !strings.Contains(err.Error(), "max 20") {
		t.Fatalf("expected max-20 project cap error, got %v", err)
	}
}

// TestScheduleCreateScheduledThreadKindAndTomteIsolation pins Backend PR A:
// createScheduledTask/CreateScheduledThread spawn a dedicated
// kind="scheduled" thread bound to the task; createThreadRequest accepts only
// "project"/"scheduled" kinds (no tomte/chat spoofing); and Tomte schedules
// keep binding to the Tomte's own kind="tomte" thread.
func TestScheduleCreateScheduledThreadKindAndTomteIsolation(t *testing.T) {
	stub := newStubModel(t, 0,
		scriptedReply{content: "Nightly audit complete."},
		scriptedReply{content: "Tomte round complete."},
	)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	caller := h.createThread(pid, map[string]any{"title": "caller"})
	cid := str(caller, "id")

	// createThreadRequest accepts kind="scheduled"; refuses spoofing.
	code, _ := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{
		"title": "spoof", "kind": "tomte",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("kind=tomte create = %d, want 400", code)
	}
	code2, _ := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{
		"title": "spoof chat", "kind": "chat",
	})
	if code2 != http.StatusBadRequest {
		t.Fatalf("kind=chat create = %d, want 400", code2)
	}
	code, created := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{
		"title": "ops scheduled", "kind": "scheduled",
	})
	if code != http.StatusCreated || str(created, "kind") != storepkg.ThreadKindScheduled {
		t.Fatalf("kind=scheduled create = %d %v", code, created)
	}

	// CreateScheduledThread wins over the bind default: the task is created
	// unbound and spawns onto its own kind="scheduled" thread on dispatch.
	var clkMu sync.Mutex
	curTime := time.Date(2026, 11, 22, 3, 0, 0, 0, time.UTC)
	h.srv.scheduler.now = func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curTime
	}

	var boundTrue bool
	res, err := h.srv.createScheduledTask(context.Background(), createScheduledTaskInput{
		ProjectID:             pid,
		CallingThreadID:       cid,
		Title:                 "Nightly sweep",
		Prompt:                "Run the nightly sweep",
		Schedule:              map[string]any{"type": "interval", "everyMs": float64(3600_000)},
		BindToCurrentThread:   &boundTrue,
		CreateScheduledThread: true,
		ClientRequestID:       "cid-dedicated-1",
	})
	if err != nil {
		t.Fatalf("createScheduledTask: %v", err)
	}
	taskID := res.Task.ID
	task, ok := h.srv.store.GetScheduledTask(taskID)
	if !ok || task.BoundThreadID == nil || !task.BindToCurrentThread {
		t.Fatalf("dedicated task must be bound to its dedicated thread up front: %+v ok=%v", task, ok)
	}
	if task.EndpointID != nil || task.Effort != nil {
		t.Fatalf("dedicated task got endpoint/effort selectors: %+v", task)
	}
	dedicated, ok := h.srv.store.GetThread(*task.BoundThreadID)
	if !ok || dedicated.Kind != storepkg.ThreadKindScheduled {
		t.Fatalf("dedicated thread kind = %q ok=%v, want scheduled", dedicated.Kind, ok)
	}
	// Dedicated threads have no lineage (createThread is called without a
	// caller context for the spawn): kind and project are the contract.
	if dedicated.ProjectID != pid {
		t.Fatalf("dedicated thread project = %q, want %q", dedicated.ProjectID, pid)
	}

	clkMu.Lock()
	curTime = curTime.Add(time.Hour)
	clkMu.Unlock()
	h.srv.processDueScheduledTasks(h.srv.bgContext())
	runs := waitScheduledRuns(t, h.srv, taskID, 1, storepkg.ScheduleRunDispatched)
	if runs[0].ThreadID == nil || *runs[0].ThreadID != *task.BoundThreadID {
		t.Fatalf("dedicated run must reuse its dedicated thread: %+v vs %v", runs[0].ThreadID, task.BoundThreadID)
	}
	waitAllTurnsFinished(t, h.srv, *runs[0].ThreadID, 1)

	// Tomte isolation: a Tomte's schedule stays bound to the Tomte's own
	// kind="tomte" thread and is never retyped to "scheduled". (createTomte
	// lives on the Tomte harness; reuse its wiring.)
	th := &tomteHarness{testServer: h}
	mux := http.NewServeMux()
	h.srv.registerTomteRoutes(mux)
	th.api = httptest.NewServer(mux)
	t.Cleanup(th.api.Close)
	tom := th.createTomte(map[string]any{
		"name": "Sweep Tomte", "role": "sweeper",
		"schedule": map[string]any{"type": "interval", "every_ms": float64(3600_000)},
	})
	tomThreadID := str(tom, "thread_id")
	tomThread, ok := h.srv.store.GetThread(tomThreadID)
	if !ok || tomThread.Kind != storepkg.ThreadKindTomte {
		t.Fatalf("tomte thread kind = %q ok=%v", tomThread.Kind, ok)
	}
	tomScheduleID := str(tom, "schedule_id")
	tomTask, ok := h.srv.store.GetScheduledTask(tomScheduleID)
	if !ok || !tomTask.BindToCurrentThread || tomTask.BoundThreadID == nil || *tomTask.BoundThreadID != tomThreadID {
		t.Fatalf("tomte task binding wrong: %+v ok=%v", tomTask, ok)
	}
	if !h.srv.isTomteSchedule(tomScheduleID) || h.srv.isTomteSchedule(taskID) {
		t.Fatal("isTomteSchedule misclassified")
	}
}
