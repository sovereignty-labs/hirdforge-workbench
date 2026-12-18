package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// syncKeychain is a concurrency-safe in-memory keychain for P14 -race tests.
type syncKeychain struct {
	mu      sync.Mutex
	m       map[string]string
	setErr  error
	getErr  error
	sets    int
	deletes int
}

func newSyncKeychain() *syncKeychain {
	return &syncKeychain{m: map[string]string{}}
}

func (k *syncKeychain) Set(account, secret string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.setErr != nil {
		return k.setErr
	}
	k.sets++
	k.m[account] = secret
	return nil
}

func (k *syncKeychain) Get(account string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.getErr != nil {
		return "", k.getErr
	}
	v, ok := k.m[account]
	if !ok {
		return "", errKeychainNotFound
	}
	return v, nil
}

func (k *syncKeychain) Delete(account string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.deletes++
	delete(k.m, account)
	return nil
}

func (k *syncKeychain) has(account string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.m[account]
	return ok
}

func reqRaw(t *testing.T, h *testServer, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func waitPendingSecretReq(t *testing.T, srv *Server, threadID string, wantCount int) []storepkg.SecretRequest {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var pending []storepkg.SecretRequest
		for _, r := range srv.store.ListSecretRequests(threadID) {
			if r.Status == storepkg.SecretRequestPending {
				pending = append(pending, r)
			}
		}
		if len(pending) >= wantCount {
			return pending
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("thread %s never reached %d pending secret requests", threadID, wantCount)
	return nil
}

// TestSecretRequestRoundTripAndZeroLeakage exercises the full P14 round-trip:
// blocking request_secret -> private REST submit -> one-time ConsumeSecretRef
// -> second-use conflict -> full SQLite + WS zero-leakage scan.
func TestSecretRequestRoundTripAndZeroLeakage(t *testing.T) {
	const sentinel = "whsec_SUPER_SECRET_SENTINEL_9f4b2e1c8841"

	h := newTestServerWith(t, nil)
	kc := newSyncKeychain()
	h.srv.keychain = kc

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "secrets round-trip"})
	tid := str(th, "id")

	// Start blocking request_secret tool call in background goroutine.
	tool := &requestSecretTool{server: h.srv, threadID: tid, sessionID: "s_1_test0001", ctx: context.Background()}
	resCh := make(chan toolpkg.ToolResult, 1)
	go func() {
		resCh <- tool.Execute(map[string]interface{}{
			"label":       "Webhook signing secret",
			"reason":      "Sign scheduled task webhook payload",
			"placeholder": "whsec_...",
		})
	}()

	// Wait until the pending prompt card is durable.
	pending := waitPendingSecretReq(t, h.srv, tid, 1)
	reqID := pending[0].ID

	// GET /api/v1/threads/{id}/secret-requests lists the pending card.
	rec := reqRaw(t, h, "GET", "/api/v1/threads/"+tid+"/secret-requests", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET secret-requests = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), sentinel) {
		t.Fatal("sentinel leaked in GET secret-requests")
	}

	// Operator submits the secret privately.
	subRec := reqRaw(t, h, "POST", "/api/v1/threads/"+tid+"/secret-requests/"+reqID+"/submit", map[string]any{
		"value": sentinel,
	})
	if subRec.Code != http.StatusOK {
		t.Fatalf("POST submit = %d: %s", subRec.Code, subRec.Body.String())
	}
	if strings.Contains(subRec.Body.String(), sentinel) {
		t.Fatal("sentinel leaked in POST submit response")
	}

	// Tool call must unblock with submitted + opaque secretRef (never the value).
	var toolRes toolpkg.ToolResult
	select {
	case toolRes = <-resCh:
	case <-time.After(5 * time.Second):
		t.Fatal("request_secret did not unblock after submit")
	}
	if toolRes.Error != "" {
		t.Fatalf("request_secret error: %s", toolRes.Error)
	}
	if strings.Contains(toolRes.Output, sentinel) {
		t.Fatalf("sentinel leaked in request_secret tool output: %s", toolRes.Output)
	}

	var parsed struct {
		Status    string `json:"status"`
		RequestID string `json:"requestId"`
		SecretRef string `json:"secretRef"`
		ExpiresAt string `json:"expiresAt"`
		Label     string `json:"label"`
	}
	if err := json.Unmarshal([]byte(toolRes.Output), &parsed); err != nil {
		t.Fatalf("unmarshal tool output: %v (%s)", err, toolRes.Output)
	}
	if parsed.Status != "submitted" || parsed.RequestID != reqID || !strings.HasPrefix(parsed.SecretRef, "sref_") || parsed.ExpiresAt == "" || parsed.Label != "Webhook signing secret" {
		t.Fatalf("unexpected tool output: %+v", parsed)
	}
	if !kc.has(secretKeychainPrefix + parsed.SecretRef) {
		t.Fatal("expected secret to be staged in keychain before consumption")
	}

	// First ConsumeSecretRef succeeds and deletes keychain slot immediately.
	gotVal, err := h.srv.ConsumeSecretRef(context.Background(), tid, parsed.SecretRef, "schedule_task:st_1_abcd")
	if err != nil {
		t.Fatalf("ConsumeSecretRef: %v", err)
	}
	if gotVal != sentinel {
		t.Fatalf("consumed secret mismatch")
	}
	if kc.has(secretKeychainPrefix + parsed.SecretRef) {
		t.Fatal("keychain slot must be deleted immediately after ConsumeSecretRef")
	}

	// Second ConsumeSecretRef fails loudly with Conflict.
	if _, err := h.srv.ConsumeSecretRef(context.Background(), tid, parsed.SecretRef, "schedule_task:st_2_efgh"); err == nil || !strings.Contains(err.Error(), "already consumed") {
		t.Fatalf("expected already-consumed error on second use, got %v", err)
	}

	// GET secret-requests must omit secret_ref_id once consumed (P14 §1.2).
	afterGet := reqRaw(t, h, "GET", "/api/v1/threads/"+tid+"/secret-requests", nil)
	if afterGet.Code != http.StatusOK {
		t.Fatalf("GET secret-requests after consume = %d", afterGet.Code)
	}
	if strings.Contains(afterGet.Body.String(), parsed.SecretRef) {
		t.Fatalf("consumed secretRef must not appear in GET secret-requests: %s", afterGet.Body.String())
	}

	// Zero-leakage scan across EVERY SQLite table and raw DB bytes (P14 §4/§6).
	dbPath := filepath.Join(h.srv.DataDir(), "state.sqlite")
	rawDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	defer rawDB.Close()

	tables := []string{"events", "messages", "turns", "secret_requests", "secret_refs", "approval_records", "sessions", "threads"}
	for _, tbl := range tables {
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
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatalf("scan row in %s: %v", tbl, err)
			}
			for i, v := range vals {
				var s string
				switch x := v.(type) {
				case string:
					s = x
				case []byte:
					s = string(x)
				}
				if strings.Contains(s, sentinel) {
					t.Fatalf("ZERO-LEAKAGE VIOLATION: sentinel found in %s.%s", tbl, cols[i])
				}
			}
		}
		rows.Close()
	}

	// Also check WS replay ring for zero leakage.
	_, ringEvents, _, subID, _ := h.srv.events.connect(tid, 0)
	defer h.srv.events.unsubscribe(tid, subID)
	for _, ev := range ringEvents {
		b, _ := json.Marshal(ev)
		if strings.Contains(string(b), sentinel) {
			t.Fatalf("ZERO-LEAKAGE VIOLATION: sentinel found in WS replay ring: %s", string(b))
		}
	}

	// Also check raw state.sqlite bytes on disk (after WAL checkpoint via Close).
	rawBytes, err := os.ReadFile(dbPath)
	if err == nil && strings.Contains(string(rawBytes), sentinel) {
		t.Fatal("ZERO-LEAKAGE VIOLATION: sentinel found in raw state.sqlite file bytes")
	}
}

func TestSecretRefThreadIsolationAndConcurrentConsume(t *testing.T) {
	h := newTestServerWith(t, nil)
	kc := newSyncKeychain()
	h.srv.keychain = kc

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	thA := h.createThread(str(proj, "id"), map[string]any{"title": "thread A"})
	thB := h.createThread(str(proj, "id"), map[string]any{"title": "thread B"})
	tidA, tidB := str(thA, "id"), str(thB, "id")

	// Request & submit on thread A.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan secretResolution, 1)
	go func() {
		res, err := h.srv.requestSecret(ctx, tidA, "", requestSecretInput{Label: "Token", Reason: "Test"})
		if err != nil {
			t.Errorf("requestSecret: %v", err)
			return
		}
		done <- res
	}()
	pending := waitPendingSecretReq(t, h.srv, tidA, 1)
	if _, _, err := h.srv.submitSecretRequest(tidA, pending[0].ID, "tok-thread-a"); err != nil {
		t.Fatalf("submitSecretRequest: %v", err)
	}
	res := <-done

	// Thread B cannot consume Thread A's ref.
	if _, err := h.srv.ConsumeSecretRef(context.Background(), tidB, res.SecretRef, "wrong-thread"); err == nil {
		t.Fatal("expected wrong-thread ConsumeSecretRef to fail")
	}
	if !kc.has(secretKeychainPrefix + res.SecretRef) {
		t.Fatal("rejected wrong-thread consume must not delete keychain slot")
	}

	// 8 concurrent consumers racing on thread A: exactly 1 succeeds.
	const workers = 8
	var wins atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			v, err := h.srv.ConsumeSecretRef(context.Background(), tidA, res.SecretRef, "racer")
			if err == nil && v == "tok-thread-a" {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("concurrent ConsumeSecretRef wins = %d, want 1", wins.Load())
	}
	if kc.has(secretKeychainPrefix + res.SecretRef) {
		t.Fatal("keychain slot must be deleted after concurrent consume")
	}
}

func TestSecretRequestCancelTimeoutAndCtxCancel(t *testing.T) {
	h := newTestServerWith(t, nil)
	kc := newSyncKeychain()
	h.srv.keychain = kc
	h.srv.secrets.minTimeout = 20 * time.Millisecond

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "cancel + timeout"})
	tid := str(th, "id")

	// 1. Operator cancel via REST.
	tool := &requestSecretTool{server: h.srv, threadID: tid, ctx: context.Background()}
	ch1 := make(chan toolpkg.ToolResult, 1)
	go func() {
		ch1 <- tool.Execute(map[string]interface{}{"label": "Cancel Me", "reason": "Test cancel"})
	}()
	p1 := waitPendingSecretReq(t, h.srv, tid, 1)
	cancelRec := reqRaw(t, h, "POST", "/api/v1/threads/"+tid+"/secret-requests/"+p1[0].ID+"/cancel", map[string]any{"reason": "not now"})
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("POST cancel = %d: %s", cancelRec.Code, cancelRec.Body.String())
	}
	r1 := <-ch1
	if r1.Error != "" || !strings.Contains(r1.Output, `"status": "cancelled"`) || !strings.Contains(r1.Output, `"reason": "not now"`) {
		t.Fatalf("unexpected cancel tool result: %+v", r1)
	}
	if len(h.srv.store.ListThreadSecretRefs(tid)) != 0 {
		t.Fatal("cancel must not create any secret_refs")
	}

	// 2. timeoutMs expiry.
	r2 := tool.Execute(map[string]interface{}{
		"label":     "Timeout Me",
		"reason":    "Test timeout",
		"timeoutMs": float64(50),
	})
	if r2.Error != "" || !strings.Contains(r2.Output, `"status": "timed_out"`) {
		t.Fatalf("unexpected timeout tool result: %+v", r2)
	}
	if len(h.srv.store.ListThreadSecretRefs(tid)) != 0 {
		t.Fatal("timeout must not create any secret_refs")
	}

	// 3. Session ctx cancel.
	sctx, scancel := context.WithCancel(context.Background())
	tool3 := &requestSecretTool{server: h.srv, threadID: tid, ctx: sctx}
	ch3 := make(chan toolpkg.ToolResult, 1)
	go func() {
		ch3 <- tool3.Execute(map[string]interface{}{"label": "Stop Me", "reason": "Test stop"})
	}()
	waitPendingSecretReq(t, h.srv, tid, 1)
	scancel()
	r3 := <-ch3
	if r3.Error != "" || !strings.Contains(r3.Output, `"status": "cancelled"`) {
		t.Fatalf("unexpected ctx cancel tool result: %+v", r3)
	}
}

func TestSecretRequestClientRequestIDIdempotency(t *testing.T) {
	h := newTestServerWith(t, nil)
	kc := newSyncKeychain()
	h.srv.keychain = kc

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "idempotency"})
	tid := str(th, "id")

	ch1 := make(chan secretResolution, 1)
	ch2 := make(chan secretResolution, 1)
	in := requestSecretInput{Label: "Webhook Key", Reason: "Sign", ClientRequestID: "cid-1"}

	go func() {
		res, err := h.srv.requestSecret(context.Background(), tid, "", in)
		if err != nil {
			t.Errorf("call 1: %v", err)
			return
		}
		ch1 <- res
	}()
	p := waitPendingSecretReq(t, h.srv, tid, 1)

	// Retry while still pending: attaches to same card without creating a second request.
	go func() {
		res, err := h.srv.requestSecret(context.Background(), tid, "", in)
		if err != nil {
			t.Errorf("call 2: %v", err)
			return
		}
		ch2 <- res
	}()
	// Wait deterministically until the retry goroutine attaches as a second
	// live waiter on the same pending request before resolving it.
	waitDeadline := time.Now().Add(5 * time.Second)
	attached := 0
	for time.Now().Before(waitDeadline) {
		h.srv.secrets.mu.Lock()
		attached = len(h.srv.secrets.waiters[p[0].ID])
		h.srv.secrets.mu.Unlock()
		if attached >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if attached < 2 {
		t.Fatalf("expected 2 live waiters on idempotent secret request %s, got %d", p[0].ID, attached)
	}

	if got := len(h.srv.store.ListSecretRequests(tid)); got != 1 {
		t.Fatalf("expected 1 secret_request row for idempotent retry, got %d", got)
	}

	if _, _, err := h.srv.submitSecretRequest(tid, p[0].ID, "idem-secret"); err != nil {
		t.Fatalf("submitSecretRequest: %v", err)
	}
	res1, res2 := <-ch1, <-ch2
	if res1.RequestID != res2.RequestID || res1.SecretRef != res2.SecretRef || res1.SecretRef == "" {
		t.Fatalf("idempotent waiters got mismatched resolutions: %+v vs %+v", res1, res2)
	}

	// Retry AFTER submit returns same handle immediately without re-prompting.
	res3, err := h.srv.requestSecret(context.Background(), tid, "", in)
	if err != nil {
		t.Fatalf("call 3 after submit: %v", err)
	}
	if res3.Status != storepkg.SecretRequestSubmitted || res3.SecretRef != res1.SecretRef {
		t.Fatalf("post-submit idempotent retry mismatch: %+v", res3)
	}
}

func TestSecretKeychainUnavailableRefusal(t *testing.T) {
	const sentinel = "sk-keychain-fail-sentinel-777"

	h := newTestServerWith(t, nil)
	kc := newSyncKeychain()
	// Adversarial keychain error that echoes the secret value back!
	kc.setErr = errors.New("dbus secret service down while saving " + sentinel)
	h.srv.keychain = kc

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "kc fault"})
	tid := str(th, "id")

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	defer func() { cancel(); wg.Wait() }()
	go func() {
		defer wg.Done()
		_, _ = h.srv.requestSecret(ctx, tid, "", requestSecretInput{Label: "API Key", Reason: "Deploy"})
	}()
	p := waitPendingSecretReq(t, h.srv, tid, 1)

	rec := reqRaw(t, h, "POST", "/api/v1/threads/"+tid+"/secret-requests/"+p[0].ID+"/submit", map[string]any{
		"value": sentinel,
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST submit on keychain fault = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), sentinel) {
		t.Fatalf("sentinel leaked in 503 error response: %s", rec.Body.String())
	}
	// Request stays pending and zero secret_refs were created.
	got, ok := h.srv.store.GetSecretRequest(tid, p[0].ID)
	if !ok || got.Status != storepkg.SecretRequestPending {
		t.Fatalf("request after keychain failure: ok=%v status=%s, want pending", ok, got.Status)
	}
	if refs := h.srv.store.ListThreadSecretRefs(tid); len(refs) != 0 {
		t.Fatalf("expected 0 secret_refs after keychain failure, got %d", len(refs))
	}
}

func TestSecretExpirySweeperRevokeArchiveAndRestartRecovery(t *testing.T) {
	h := newTestServerWith(t, nil)
	kc := newSyncKeychain()
	h.srv.keychain = kc

	nowT := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	h.srv.secrets.now = func() time.Time { return nowT }
	h.srv.secrets.refTTL = 5 * time.Minute

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "sweep + recovery"})
	tid := str(th, "id")

	// 1. Create and submit ref1, then advance clock past TTL and run sweeper.
	req1, _, err := h.srv.store.CreateSecretRequest(storepkg.SecretRequest{
		ThreadID:  tid,
		Label:     "Expiring",
		Reason:    "TTL test",
		ExpiresAt: nowT.Add(10 * time.Minute).Format(time.RFC3339),
		CreatedAt: nowT.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest: %v", err)
	}
	_, ref1, err := h.srv.submitSecretRequest(tid, req1.ID, "ephemeral-1")
	if err != nil {
		t.Fatalf("submitSecretRequest: %v", err)
	}
	if !kc.has(ref1.KeychainAccount) {
		t.Fatal("expected ref1 in keychain")
	}

	nowT = nowT.Add(6 * time.Minute)
	h.srv.sweepExpiredSecretRefs()
	if kc.has(ref1.KeychainAccount) {
		t.Fatal("sweeper must delete expired keychain entry")
	}
	gotRef1, _ := h.srv.store.GetSecretRef(ref1.ID)
	if gotRef1.State != storepkg.SecretRefExpired {
		t.Fatalf("ref1 state = %s, want expired", gotRef1.State)
	}

	// 2. Explicit operator revoke via REST.
	req2, _, _ := h.srv.store.CreateSecretRequest(storepkg.SecretRequest{
		ThreadID:  tid,
		Label:     "Revokable",
		Reason:    "Revoke test",
		ExpiresAt: nowT.Add(10 * time.Minute).Format(time.RFC3339),
		CreatedAt: nowT.Format(time.RFC3339),
	})
	_, ref2, err := h.srv.submitSecretRequest(tid, req2.ID, "ephemeral-2")
	if err != nil {
		t.Fatalf("submitSecretRequest 2: %v", err)
	}
	delRec := reqRaw(t, h, "DELETE", "/api/v1/threads/"+tid+"/secret-refs/"+ref2.ID, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE secret-ref = %d: %s", delRec.Code, delRec.Body.String())
	}
	if kc.has(ref2.KeychainAccount) {
		t.Fatal("revoke must delete keychain entry")
	}

	// 3. Thread archive revokes remaining available refs and deletes keychain entries.
	req3, _, _ := h.srv.store.CreateSecretRequest(storepkg.SecretRequest{
		ThreadID:  tid,
		Label:     "ArchiveCleanup",
		Reason:    "Archive test",
		ExpiresAt: nowT.Add(10 * time.Minute).Format(time.RFC3339),
		CreatedAt: nowT.Format(time.RFC3339),
	})
	_, ref3, err := h.srv.submitSecretRequest(tid, req3.ID, "ephemeral-3")
	if err != nil {
		t.Fatalf("submitSecretRequest 3: %v", err)
	}
	archRec := reqRaw(t, h, "POST", "/api/v1/threads/"+tid+"/archive", nil)
	if archRec.Code != http.StatusOK {
		t.Fatalf("archive thread = %d: %s", archRec.Code, archRec.Body.String())
	}
	if kc.has(ref3.KeychainAccount) {
		t.Fatal("archiving thread must delete staged keychain entries")
	}
	gotRef3, _ := h.srv.store.GetSecretRef(ref3.ID)
	if gotRef3.State != storepkg.SecretRefRevoked {
		t.Fatalf("ref3 state after archive = %s, want revoked", gotRef3.State)
	}

	// 4. Restart recovery settles pending requests to expired loudly.
	th2 := h.createThread(str(proj, "id"), map[string]any{"title": "recovery thread"})
	tid2 := str(th2, "id")
	pendingReq, _, err := h.srv.store.CreateSecretRequest(storepkg.SecretRequest{
		ThreadID:  tid2,
		Label:     "CrashOrphan",
		Reason:    "Before restart",
		ExpiresAt: nowT.Add(10 * time.Minute).Format(time.RFC3339),
		CreatedAt: nowT.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("create pending req: %v", err)
	}
	h.srv.settleSecretRequestsOnRecovery()
	afterRec, ok := h.srv.store.GetSecretRequest(tid2, pendingReq.ID)
	if !ok || afterRec.Status != storepkg.SecretRequestExpired {
		t.Fatalf("pending req after recovery: ok=%v status=%s, want expired", ok, afterRec.Status)
	}
	var sawRecoveryEvent bool
	for _, ev := range h.srv.store.ListEvents() {
		if ev.ThreadID == nil || *ev.ThreadID != tid2 {
			continue
		}
		if ev.Kind == "persist.recovery.secret_request_expired" {
			sawRecoveryEvent = true
			break
		}
	}
	if !sawRecoveryEvent {
		t.Fatal("expected loud persist.recovery.secret_request_expired event on recovery")
	}
}

func TestSecretPolicyCapsAndSizeLimit(t *testing.T) {
	// Policy: request_secret is tierFree in every mode (P14 §5).
	for _, mode := range []string{modeStandard, modeManaged, modeUnmanaged} {
		tier, rule, _ := classify(mode, requestSecretToolName, map[string]any{"label": "k", "reason": "r"}, "/tmp")
		if tier != tierFree || rule != "secret.request" {
			t.Fatalf("classify(%s, request_secret) = (%s, %s), want (free, secret.request)", mode, tier, rule)
		}
	}

	h := newTestServerWith(t, nil)
	kc := newSyncKeychain()
	h.srv.keychain = kc

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "caps"})
	tid := str(th, "id")

	// Pending cap = 3 (D43 §7.4).
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(3)
	defer func() { cancel(); wg.Wait() }()
	for i := 0; i < 3; i++ {
		go func() {
			defer wg.Done()
			_, _ = h.srv.requestSecret(ctx, tid, "", requestSecretInput{Label: "L", Reason: "R"})
		}()
	}
	p := waitPendingSecretReq(t, h.srv, tid, 3)

	// 4th pending request must fail loudly with Conflict.
	_, err := h.srv.requestSecret(ctx, tid, "", requestSecretInput{Label: "4th", Reason: "Over cap"})
	if err == nil || !strings.Contains(err.Error(), "max 3") {
		t.Fatalf("expected max-3 cap error, got %v", err)
	}

	// Secret size limit = 16 KiB (D43 §7.6).
	oversized := strings.Repeat("a", secretMaxValueBytes+1)
	overRec := reqRaw(t, h, "POST", "/api/v1/threads/"+tid+"/secret-requests/"+p[0].ID+"/submit", map[string]any{
		"value": oversized,
	})
	if overRec.Code != http.StatusBadRequest {
		t.Fatalf("oversized submit = %d, want 400 (%s)", overRec.Code, overRec.Body.String())
	}

	// Exact 16 KiB succeeds.
	exact := strings.Repeat("b", secretMaxValueBytes)
	okRec := reqRaw(t, h, "POST", "/api/v1/threads/"+tid+"/secret-requests/"+p[0].ID+"/submit", map[string]any{
		"value": exact,
	})
	if okRec.Code != http.StatusOK {
		t.Fatalf("exact 16 KiB submit = %d, want 200 (%s)", okRec.Code, okRec.Body.String())
	}

	// Tool schema: only required keys (label, reason) appear in Parameters()
	// so toolDefsFor does not make optional args required.
	reg := toolpkg.NewRegistry()
	reg.Register(&requestSecretTool{server: h.srv, threadID: tid})
	defs := toolDefsFor(reg)
	if len(defs) != 1 || defs[0].Function.Name != requestSecretToolName {
		t.Fatalf("unexpected tool defs: %+v", defs)
	}
	if len(defs[0].Function.Parameters.Required) != 2 {
		t.Fatalf("expected exactly 2 required params (label, reason), got %v", defs[0].Function.Parameters.Required)
	}
}
