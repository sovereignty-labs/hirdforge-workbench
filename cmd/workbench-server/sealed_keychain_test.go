package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

func TestSealedFileKeychainRoundTripAndSecurity(t *testing.T) {
	dir := t.TempDir()
	key := "test-sealed-master-key-phrase-one"

	kc, err := newSealedFileKeychain(dir, key)
	if err != nil {
		t.Fatalf("newSealedFileKeychain: %v", err)
	}

	// Missing account returns sentinel errKeychainNotFound; Delete is idempotent.
	if _, err := kc.Get("acct-missing"); !errors.Is(err, errKeychainNotFound) {
		t.Fatalf("Get missing = %v, want errKeychainNotFound", err)
	}
	if err := kc.Delete("acct-missing"); err != nil {
		t.Fatalf("Delete missing = %v, want nil", err)
	}

	const acct = "secret-account-alpha"
	const val = "sensitive-operator-credential-value"
	if err := kc.Set(acct, val); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// File must exist with 0600 permissions and ZERO plaintext leakage.
	sealedPath := filepath.Join(dir, sealedKeychainFile)
	info, err := os.Stat(sealedPath)
	if err != nil {
		t.Fatalf("stat sealed file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("sealed file perm = %o, want 0600", perm)
	}
	raw, err := os.ReadFile(sealedPath)
	if err != nil {
		t.Fatalf("read sealed file: %v", err)
	}
	if bytes.Contains(raw, []byte(val)) || bytes.Contains(raw, []byte(acct)) {
		t.Fatalf("sealed file leaked plaintext bytes")
	}

	// Reopening with the same key reads the persisted secret back.
	kc2, err := newSealedFileKeychain(dir, key)
	if err != nil {
		t.Fatalf("reopen sealed keychain: %v", err)
	}
	got, err := kc2.Get(acct)
	if err != nil || got != val {
		t.Fatalf("reopen Get = (%q, %v), want (%q, nil)", got, err, val)
	}

	// Wrong key must refuse to decrypt AND refuse to overwrite the file on Set.
	wrong, err := newSealedFileKeychain(dir, "different-master-key-phrase-two")
	if err != nil {
		t.Fatalf("wrong-key init: %v", err)
	}
	if _, err := wrong.Get(acct); err == nil || errors.Is(err, errKeychainNotFound) {
		t.Fatalf("wrong key Get = %v, want decryption error", err)
	}
	if err := wrong.Set("other", "value"); err == nil {
		t.Fatalf("wrong key Set succeeded, want refusal without clobbering")
	}

	// Original key still reads intact; Delete removes entry cleanly.
	if got, err := kc2.Get(acct); err != nil || got != val {
		t.Fatalf("after wrong-key attempt Get = (%q, %v), want intact", got, err)
	}
	if err := kc2.Delete(acct); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := kc2.Get(acct); !errors.Is(err, errKeychainNotFound) {
		t.Fatalf("Get after Delete = %v, want errKeychainNotFound", err)
	}
}

func TestResolveConfigRejectsShortKeyringKey(t *testing.T) {
	t.Setenv(envDataDir, t.TempDir())
	t.Setenv(envKeyringKey, "too-short")
	if _, err := ResolveConfig("127.0.0.1:0"); err == nil {
		t.Fatalf("ResolveConfig accepted short keyring key, want loud error")
	}

	t.Setenv(envKeyringKey, "valid-sealed-keychain-passphrase")
	cfg, err := ResolveConfig("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ResolveConfig with valid key: %v", err)
	}
	if cfg.KeyringKey != "valid-sealed-keychain-passphrase" {
		t.Fatalf("KeyringKey = %q, want configured value", cfg.KeyringKey)
	}
}

func TestSealedKeychainEndToEndP14AndP13AcrossRestart(t *testing.T) {
	dataDir := t.TempDir()
	repo := newCommittedRepo(t)
	masterKey := "k8s-sealed-keyring-master-passphrase"

	cfg := Config{
		Addr:         "127.0.0.1:0",
		DataDir:      dataDir,
		Models:       []string{"test-model"},
		DefaultModel: "test-model",
		KeyringKey:   masterKey,
		PublicURL:    "https://wb.example.test",
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Create project + thread via HTTP.
	projBody := `{"path":` + mustMarshalStr(t, repo) + `}`
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/projects", strings.NewReader(projBody)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create project %d: %s", w.Code, w.Body.String())
	}
	var proj struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &proj)

	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/projects/"+proj.ID+"/threads", strings.NewReader(`{"title":"sealed-test"}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create thread %d: %s", w.Code, w.Body.String())
	}
	var thread struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &thread)

	// P14: start blocking requestSecret and submit value via REST -> lands in sealed keychain.
	reqResCh := make(chan secretResolution, 1)
	go func() {
		res, _ := srv.requestSecret(context.Background(), thread.ID, "s_1_sealed01", requestSecretInput{
			Label:       "Webhook HMAC key",
			Reason:      "Verify incoming webhooks",
			Placeholder: "signing-key",
		})
		reqResCh <- res
	}()
	pendingReqs := waitPendingSecretReq(t, srv, thread.ID, 1)
	reqID := pendingReqs[0].ID

	const hmacSecret = "webhook-signing-phrase-for-sealed-test"
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(
		"POST",
		"/api/v1/threads/"+thread.ID+"/secret-requests/"+reqID+"/submit",
		strings.NewReader(`{"value":"`+hmacSecret+`"}`),
	))
	res := <-reqResCh
	if res.Status != "submitted" {
		t.Fatalf("requestSecret resolved = %+v, want submitted", res)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("submit secret %d: %s", w.Code, w.Body.String())
	}
	var submitResp struct {
		SecretRef struct {
			ID string `json:"id"`
		} `json:"secret_ref"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &submitResp)
	if submitResp.SecretRef.ID == "" {
		t.Fatalf("expected secret_ref.id in submit response: %s", w.Body.String())
	}

	// P13: create a signed webhook task consuming that secretRef.
	createSched := map[string]any{
		"title":           "Signed webhook task",
		"prompt":          "Handle {{webhook.body}}",
		"bound_thread_id": thread.ID,
		"schedule": map[string]any{
			"type": "webhook",
			"signature": map[string]any{
				"header":    "X-Hub-Sig",
				"encoding":  "hex",
				"prefix":    "sha256=",
				"secretRef": submitResp.SecretRef.ID,
			},
		},
	}
	b, _ := json.Marshal(createSched)
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/projects/"+proj.ID+"/scheduled-tasks", bytes.NewReader(b)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create scheduled task %d: %s", w.Code, w.Body.String())
	}
	var schedResp struct {
		ScheduledTask struct {
			ID string `json:"id"`
		} `json:"scheduled_task"`
		WebhookPath string `json:"webhook_path"`
		WebhookURL  string `json:"webhook_url"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &schedResp)
	if !strings.HasPrefix(schedResp.WebhookURL, "https://wb.example.test/webhooks/") {
		t.Fatalf("webhook_url = %q, want https://wb.example.test/webhooks/...", schedResp.WebhookURL)
	}

	// Close server and restart with the same dataDir + KeyringKey.
	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}

	srv2, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer restart: %v", err)
	}
	defer func() { _ = srv2.Close() }()

	// Deliver an HMAC-signed webhook to the restarted server — must verify using sealed keychain!
	payload := `{"event":"deploy"}`
	mac := hmac.New(sha256.New, []byte(hmacSecret))
	mac.Write([]byte(payload))
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	whReq := httptest.NewRequest("POST", schedResp.WebhookPath, strings.NewReader(payload))
	whReq.Header.Set("Content-Type", "application/json")
	whReq.Header.Set("X-Hub-Sig", sig)
	w = httptest.NewRecorder()
	srv2.Handler().ServeHTTP(w, whReq)
	if w.Code != http.StatusAccepted {
		t.Fatalf("webhook after restart %d: %s", w.Code, w.Body.String())
	}

	// Wait for the async webhook dispatch goroutine to finish before closing DB.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs := srv2.store.ListScheduledTaskRuns(schedResp.ScheduledTask.ID, 5)
		if len(runs) > 0 && runs[0].State != storepkg.ScheduleRunPending {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestThreadChildTasksRESTListAndCancel(t *testing.T) {
	srv, proj, parentThread := newTestServerWithThread(t)
	defer func() { _ = srv.Close() }()

	// Empty list returns [] (not null).
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/threads/"+parentThread+"/tasks", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET tasks %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"tasks":[]`) {
		t.Fatalf("expected empty tasks array, got %s", w.Body.String())
	}

	// Create a queued child task record.
	ct, err := srv.store.CreateChildTask(storepkg.ChildTask{
		ParentThreadID:  parentThread,
		ParentSessionID: "s_1_parent",
		ProjectID:       proj,
		ChildThreadID:   "t_2_child",
		Prompt:          "Run unit tests in background",
		WorktreePath:    "/tmp/wt",
		Branch:          "wb/test/child",
	})
	if err != nil {
		t.Fatalf("CreateChildTask: %v", err)
	}

	// List returns the task.
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/threads/"+parentThread+"/tasks", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET tasks %d: %s", w.Code, w.Body.String())
	}
	var listResp struct {
		Tasks []storepkg.ChildTask `json:"tasks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode tasks: %v", err)
	}
	if len(listResp.Tasks) != 1 || listResp.Tasks[0].ID != ct.ID || listResp.Tasks[0].State != storepkg.ChildTaskQueued {
		t.Fatalf("tasks = %+v, want [%s queued]", listResp.Tasks, ct.ID)
	}

	// Cancel via wrong parent thread returns 404.
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/threads/t_other/tasks/"+ct.ID+"/cancel", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("cancel wrong parent = %d, want 404", w.Code)
	}

	// Cancel via owning parent thread transitions queued -> cancelled.
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/threads/"+parentThread+"/tasks/"+ct.ID+"/cancel", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("cancel task %d: %s", w.Code, w.Body.String())
	}
	var cancelResp struct {
		Task storepkg.ChildTask `json:"task"`
		Note string             `json:"note"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &cancelResp)
	if cancelResp.Task.State != storepkg.ChildTaskCancelled {
		t.Fatalf("cancelled state = %q, want cancelled", cancelResp.Task.State)
	}

	// Second cancel is idempotent (200 with note).
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/threads/"+parentThread+"/tasks/"+ct.ID+"/cancel", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("second cancel %d: %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &cancelResp)
	if cancelResp.Task.State != storepkg.ChildTaskCancelled || cancelResp.Note == "" {
		t.Fatalf("second cancel = %+v, want cancelled with note", cancelResp)
	}
	_ = context.Background()
}

func mustMarshalStr(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newTestServerWithThread(t *testing.T) (*Server, string, string) {
	t.Helper()
	repo := newCommittedRepo(t)
	srv, err := NewServer(Config{
		Addr:         "127.0.0.1:0",
		DataDir:      t.TempDir(),
		Models:       []string{"test-model"},
		DefaultModel: "test-model",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/projects", strings.NewReader(`{"path":`+mustMarshalStr(t, repo)+`}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create project %d: %s", w.Code, w.Body.String())
	}
	var proj struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &proj)

	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/projects/"+proj.ID+"/threads", strings.NewReader(`{"title":"parent"}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create thread %d: %s", w.Code, w.Body.String())
	}
	var th struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &th)
	return srv, proj.ID, th.ID
}

// TestUnifiedSecretKeyOnlyAllowsEndpointsAndTOTP verifies that setting ONLY
// HIRDFORGE_WORKBENCH_SECRET_KEY (with KeyringKey unset and no OS Secret
// Service) enables BOTH sealed-file keychain storage for POST /api/v1/endpoints
// AND auth.SecretBox for TOTP enrollment, persisting cleanly across restarts.
func TestUnifiedSecretKeyOnlyAllowsEndpointsAndTOTP(t *testing.T) {
	dataDir := t.TempDir()
	const masterSecret = "headless-single-master-secret-key-01"
	const epAPIKey = "test-provider-placeholder-key-01"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/openai/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+epAPIKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gemini-2.5-flash"}]}`))
	}))
	defer upstream.Close()

	cfg := Config{
		Addr:      "127.0.0.1:0",
		DataDir:   dataDir,
		SecretKey: masterSecret,
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer(SecretKey only): %v", err)
	}

	// Setup status reports TOTP available and setup needed.
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/setup/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("setup status = %d: %s", w.Code, w.Body.String())
	}
	var statusResp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &statusResp)
	if statusResp["totp_available"] != true {
		t.Fatalf("totp_available = %v, want true", statusResp["totp_available"])
	}

	// First-run owner setup issues wb_muser + wb_mcsrf cookies.
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(`{"username":"owner","password":"correct-horse-battery"}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("auth/setup = %d: %s", w.Code, w.Body.String())
	}
	var sessionCookie, csrfCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		switch c.Name {
		case multiUserSessionCookieName:
			sessionCookie = c
		case multiUserCSRFCookieName:
			csrfCookie = c
		}
	}
	if sessionCookie == nil || csrfCookie == nil {
		t.Fatalf("auth/setup did not set session+csrf cookies: %+v", w.Result().Cookies())
	}

	// 1. TOTP enrollment works with SecretKey alone.
	totpReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/totp/enroll", nil)
	totpReq.AddCookie(sessionCookie)
	totpReq.Header.Set("X-CSRF-Token", csrfCookie.Value)
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, totpReq)
	if w.Code != http.StatusOK {
		t.Fatalf("totp/enroll = %d: %s", w.Code, w.Body.String())
	}
	var totpResp struct {
		ProvisioningURI string `json:"provisioning_uri"`
		Secret          string `json:"secret"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &totpResp)
	if totpResp.ProvisioningURI == "" || totpResp.Secret == "" {
		t.Fatalf("totp/enroll missing uri/secret: %s", w.Body.String())
	}

	// 2. POST /api/v1/endpoints with an API key seals into secrets.sealed without OS keyring.
	epBody := `{"name":"Google Gemini","base_url":"` + upstream.URL + `/v1beta/openai","api_key":"` + epAPIKey + `"}`
	epReq := httptest.NewRequest(http.MethodPost, "/api/v1/endpoints", strings.NewReader(epBody))
	epReq.AddCookie(sessionCookie)
	epReq.Header.Set("X-CSRF-Token", csrfCookie.Value)
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, epReq)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/endpoints = %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), epAPIKey) {
		t.Fatalf("endpoint response leaked API key")
	}
	var epResp struct {
		ID     string   `json:"id"`
		Models []string `json:"models"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &epResp)
	if epResp.ID == "" || len(epResp.Models) != 1 || epResp.Models[0] != "gemini-2.5-flash" {
		t.Fatalf("unexpected endpoint response: %+v", epResp)
	}

	// Sealed file exists with 0600 permissions and no plaintext leakage.
	sealedPath := filepath.Join(dataDir, sealedKeychainFile)
	info, err := os.Stat(sealedPath)
	if err != nil {
		t.Fatalf("stat %s: %v", sealedPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("sealed file perm = %o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(sealedPath)
	if err != nil {
		t.Fatalf("read %s: %v", sealedPath, err)
	}
	if bytes.Contains(raw, []byte(epAPIKey)) {
		t.Fatalf("secrets.sealed leaked endpoint API key in plaintext")
	}

	// Domain separation: direct newSealedFileKeychain with the same string must NOT decrypt
	// a file sealed via SecretKey HKDF derivation.
	directKC, err := newSealedFileKeychain(dataDir, masterSecret)
	if err != nil {
		t.Fatalf("newSealedFileKeychain: %v", err)
	}
	if _, err := directKC.Get(inferenceKeyAccount(upstream.URL + "/v1beta/openai")); err == nil {
		t.Fatalf("direct KeyringKey keychain decrypted SecretKey-derived secrets.sealed; missing domain separation")
	}

	// Restart with same DataDir + SecretKey: endpoint probe still authenticates using sealed key.
	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	srv2, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer restart: %v", err)
	}
	defer func() { _ = srv2.Close() }()

	modelsReq := httptest.NewRequest(http.MethodGet, "/api/v1/endpoints/"+epResp.ID+"/models", nil)
	modelsReq.AddCookie(sessionCookie)
	w = httptest.NewRecorder()
	srv2.Handler().ServeHTTP(w, modelsReq)
	if w.Code != http.StatusOK {
		t.Fatalf("GET models after restart = %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "gemini-2.5-flash") {
		t.Fatalf("GET models after restart missing model: %s", w.Body.String())
	}
}

// TestUnifiedKeyringKeyOnlyEnablesTOTPAndKeychain verifies the reverse
// direction: setting ONLY HIRDFORGE_WORKBENCH_KEYRING_KEY (with SecretKey
// unset) enables BOTH secrets.sealed AND domain-separated SecretBox for TOTP.
func TestUnifiedKeyringKeyOnlyEnablesTOTPAndKeychain(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{
		Addr:       "127.0.0.1:0",
		DataDir:    dataDir,
		KeyringKey: "headless-single-keyring-master-key-02",
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer(KeyringKey only): %v", err)
	}
	defer func() { _ = srv.Close() }()

	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/setup/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("setup status = %d: %s", w.Code, w.Body.String())
	}
	var statusResp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &statusResp)
	if statusResp["totp_available"] != true {
		t.Fatalf("totp_available = %v, want true when KeyringKey is set", statusResp["totp_available"])
	}

	// Owner setup + TOTP enrollment works with KeyringKey alone.
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(`{"username":"owner","password":"correct-horse-battery"}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("auth/setup = %d: %s", w.Code, w.Body.String())
	}
	var sessionCookie, csrfCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		switch c.Name {
		case multiUserSessionCookieName:
			sessionCookie = c
		case multiUserCSRFCookieName:
			csrfCookie = c
		}
	}
	if sessionCookie == nil || csrfCookie == nil {
		t.Fatalf("auth/setup did not set cookies")
	}

	totpReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/totp/enroll", nil)
	totpReq.AddCookie(sessionCookie)
	totpReq.Header.Set("X-CSRF-Token", csrfCookie.Value)
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, totpReq)
	if w.Code != http.StatusOK {
		t.Fatalf("totp/enroll = %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "provisioning_uri") {
		t.Fatalf("totp/enroll missing provisioning_uri: %s", w.Body.String())
	}
}
