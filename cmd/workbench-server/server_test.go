package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// newTestServer builds a Server rooted at a temp data dir (so the test never
// touches the operator's real ~/.hirdforge-workbench) and returns it with a
// handler-serving test server.
func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	cfg, err := ResolveConfig("")
	if err != nil {
		t.Fatalf("ResolveConfig() error = %v", err)
	}
	cfg.DataDir = t.TempDir()
	cfg.Token = ""

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	stopServerBackground(t, srv)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// stopServerBackground runs the full Server.Close when the test ends: it
// cancels the background context, drains live sessions (P8.1), child-task
// drivers and the sweeper, and closes the store, so no goroutine outlives its
// test (a never-closed test Server polling a deleted temp dir is what made the
// later tests crawl under -race) and nothing writes into a closed DB. Close is
// idempotent, so tests that call srv.Close() themselves are unaffected.
// Registered before ts.Close, so it runs after the HTTP server has drained
// (cleanups are LIFO).
func stopServerBackground(t *testing.T, srv *Server) {
	t.Helper()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("srv.Close() at cleanup: %v", err)
		}
	})
}

func TestHealth(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("GET /health Content-Type = %q, want application/json", ct)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	if body["status"] != "ok" {
		t.Errorf("/health status = %q, want ok", body["status"])
	}
	if body["version"] == "" {
		t.Error("/health must carry its version")
	}
}

// TestHealthEnvBanner: the optional environment banner
// (HIRDFORGE_WORKBENCH_ENV_BANNER, e.g. "STAGING") is resolved from env and
// served on /health only when non-empty — the web shell renders its amber
// staging banner from it, and prod (unset) must omit the key entirely.
func TestHealthEnvBanner(t *testing.T) {
	t.Setenv(envBanner, "STAGING")
	cfg, err := ResolveConfig("")
	if err != nil {
		t.Fatalf("ResolveConfig() error = %v", err)
	}
	if cfg.EnvBanner != "STAGING" {
		t.Fatalf("ResolveConfig EnvBanner = %q, want STAGING", cfg.EnvBanner)
	}

	ts := newTestServerWith(t, func(c *Config) { c.EnvBanner = "STAGING" })
	code, body := ts.reqJSON(http.MethodGet, "/health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /health: %d", code)
	}
	if got := str(body, "env_banner"); got != "STAGING" {
		t.Fatalf("env_banner = %q, want STAGING", got)
	}

	ts2 := newTestServerWith(t, nil)
	code, body = ts2.reqJSON(http.MethodGet, "/health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /health (banner unset): %d", code)
	}
	if _, ok := body["env_banner"]; ok {
		t.Fatalf("expected env_banner omitted when unset, got %v", body["env_banner"])
	}
}

func TestServesEmbeddedShellAtRoot(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET / Content-Type = %q, want text/html", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "Hirdforge Workbench") {
		t.Error("GET / must serve the embedded shell index")
	}
}

// TestAPIStubReturnsJSON404: before the /api/v1 routes exist, an unknown API
// path must answer explicit JSON, never the static file server's HTML 404.
func TestAPIStubReturnsJSON404(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.URL + "/api/v1/nothing")
	if err != nil {
		t.Fatalf("GET /api/v1/nothing: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /api/v1/nothing status = %d, want 404", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["error"] == "" {
		t.Error("the API 404 must carry an error message")
	}
}

// TestNewServerCreatesDataDir: the server's on-disk state root is created at
// startup (0700 — operator state, not world-readable).
func TestNewServerCreatesDataDir(t *testing.T) {
	dir := t.TempDir() + "/state"
	srv, err := NewServer(Config{Addr: "127.0.0.1:7777", DataDir: dir, Token: ""})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	if srv.DataDir() != dir {
		t.Errorf("DataDir() = %q, want %q", srv.DataDir(), dir)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat data dir: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("data dir mode = %o, want 700", info.Mode().Perm())
	}
}

// --- Task 2.3 test infrastructure -------------------------------------------

// testServer is a Server on a temp data dir with an explicit test config
// (no ambient env) plus the HTTP/WS plumbing the tests need.
type testServer struct {
	t       *testing.T
	ts      *httptest.Server
	srv     *Server
	dataDir string
}

func newTestServerWith(t *testing.T, mutate func(*Config)) *testServer {
	t.Helper()
	cfg := Config{
		Addr:         "127.0.0.1:0",
		DataDir:      t.TempDir(),
		Models:       []string{"qwen"},
		DefaultModel: "qwen",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	// Tests must be host-independent: the Wave 3.5 smart first-run default
	// probes installed CLI harnesses, and a dev box where antigravity/codex
	// is logged in would otherwise leak into chat tests (and its probe would
	// hit real binaries). Pin the builtin manifest set so only test-written
	// dataDir manifests are usable; the pin keeps builtin *names* (with a
	// command pointing at a nonexistent executable) so an override test still
	// sees the override event, while probes of builtin-only ids fail cleanly
	// and never report ready.
	prevManifests := loadBuiltinHarnessManifests
	loadBuiltinHarnessManifests = func() map[string][]byte {
		out := map[string][]byte{}
		for name := range prevManifests() {
			out[name] = []byte(`{"id":` + strconv.Quote(strings.TrimSuffix(name, ".json")) +
				`,"name":"PinnedBuiltin","driver":"acp","command":"/nonexistent/workbench-test-harness","env":{"FAKE_ACP_AGENT":"1"}}`)
		}
		return out
	}
	t.Cleanup(func() { loadBuiltinHarnessManifests = prevManifests })
	prevOSSLookPath := ossCLILookPath
	ossCLILookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	t.Cleanup(func() { ossCLILookPath = prevOSSLookPath })
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	stopServerBackground(t, srv)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &testServer{t: t, ts: ts, srv: srv, dataDir: cfg.DataDir}
}

// newTestServerWithDir starts a second server over an existing data dir
// (the restart path the orphan scan pins).
func newTestServerWithDir(t *testing.T, dataDir string) *testServer {
	t.Helper()
	return newTestServerWith(t, func(c *Config) { c.DataDir = dataDir })
}

// reqJSON issues a request with an optional JSON body and returns the status
// plus the decoded JSON object (nil when the body is not an object).
func (h *testServer) reqJSON(method, path string, body any) (int, map[string]any) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, rdr)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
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

// reqJSONAuth is reqJSON with an optional bearer token ("" = no header).
func (h *testServer) reqJSONAuth(method, path string, body any, token string) (int, map[string]any) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, rdr)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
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

// reqJSONArray is reqJSON for list endpoints.
func (h *testServer) reqJSONArray(method, path string) (int, []map[string]any) {
	h.t.Helper()
	req, err := http.NewRequest(method, h.ts.URL+path, nil)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var arr []map[string]any
	_ = json.Unmarshal(raw, &arr)
	return resp.StatusCode, arr
}

// dialWS opens the thread event socket (fails the test on handshake error).
func (h *testServer) dialWS(path string) *websocket.Conn {
	h.t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.ts.URL, "http")+path, nil)
	if err != nil {
		h.t.Fatalf("ws dial %s: %v", path, err)
	}
	return conn
}

// openProject + createThread: the happy-path conveniences tests share.
func (h *testServer) openProject(path string, extra map[string]any) map[string]any {
	h.t.Helper()
	body := map[string]any{"path": path}
	for k, v := range extra {
		body[k] = v
	}
	code, proj := h.reqJSON(http.MethodPost, "/api/v1/projects", body)
	if code != http.StatusCreated {
		h.t.Fatalf("open project %s: status = %d, body = %v", path, code, proj)
	}
	return proj
}

func (h *testServer) createThread(projectID string, body map[string]any) map[string]any {
	h.t.Helper()
	if body == nil {
		body = map[string]any{}
	}
	code, th := h.reqJSON(http.MethodPost, "/api/v1/projects/"+projectID+"/threads", body)
	if code != http.StatusCreated {
		h.t.Fatalf("create thread: status = %d, body = %v", code, th)
	}
	return th
}

// --- JSON accessors ----------------------------------------------------------

func str(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func obj(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	o, _ := m[key].(map[string]any)
	return o
}

// --- git helpers -------------------------------------------------------------

// newCommittedRepo makes a git repo with one baseline commit (a thread's
// base must be a real commit). Identity is explicit, never ambient config
// (D20 discipline, as in the Phase 1 proof).
func newCommittedRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	gitRun(t, repo, "init")
	gitRun(t, repo, "commit", "--allow-empty", "-m", "baseline")
	return repo
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=wb-test", "GIT_AUTHOR_EMAIL=wb-test@workbench.local",
		"GIT_COMMITTER_NAME=wb-test", "GIT_COMMITTER_EMAIL=wb-test@workbench.local",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// --- WS frame helpers ----------------------------------------------------------

// wsFrame mirrors the contract envelope for test-side decoding.
type wsFrame struct {
	TS        string          `json:"ts"`
	ThreadID  string          `json:"thread_id"`
	SessionID *string         `json:"session_id"`
	Seq       int64           `json:"seq"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
}

func readWSFrame(t *testing.T, conn *websocket.Conn, timeout time.Duration) wsFrame {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	var f wsFrame
	if err := conn.ReadJSON(&f); err != nil {
		t.Fatalf("ws read: %v", err)
	}
	return f
}

// waitForWSFrame reads frames until pred matches or the deadline passes.
func waitForWSFrame(t *testing.T, conn *websocket.Conn, want string, timeout time.Duration) wsFrame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for ws frame %q", want)
		}
		f := readWSFrame(t, conn, remaining)
		if f.Kind == want {
			return f
		}
	}
}

// TestServerCloseDrainsSessions pins P8.1: Close cancels and drains a live
// (parked) turn before the store closes, returns promptly, leaves the
// session WaitGroup empty, and refuses new sessions loudly afterwards.
func TestServerCloseDrainsSessions(t *testing.T) {
	parked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(func() { parked.CloseClientConnections(); parked.Close() })
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = parked.URL
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "drain"})
	tid := str(th, "id")

	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "park this turn"})
	if code != http.StatusAccepted && code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("start turn: status %d body %v", code, body)
	}
	var sid string
	deadline := time.Now().Add(10 * time.Second)
	for sid == "" {
		if id, live := h.srv.runningSession(tid); live {
			sid = id
		} else if time.Now().After(deadline) {
			t.Fatal("turn never became a running session")
		} else {
			time.Sleep(10 * time.Millisecond)
		}
	}
	host, ok := h.srv.host(tid, sid)
	if !ok {
		t.Fatal("no live host for the running session")
	}
	// A queued follow-up waiting behind the parked turn must survive the
	// shutdown as a pending item (never started, never lost).
	queued, qerr := h.srv.store.EnqueueMessage(tid, "survives shutdown", storepkg.QueueModeQueue)
	if qerr != nil {
		t.Fatalf("enqueue: %v", qerr)
	}

	start := time.Now()
	if err := h.srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if d := time.Since(start); d >= serverShutdownTimeout {
		t.Errorf("Close took %s: the live session was not drained within the bound", d)
	}
	select {
	case <-host.settled:
	default:
		t.Error("session host not settled after Close returned")
	}
	if host.isStopped() {
		t.Error("a shutdown drain must not be recorded as an operator stop")
	}
	drained := make(chan struct{})
	go func() { h.srv.sessionWG.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("session goroutines still tracked after Close returned")
	}
	if err := h.srv.Close(); err != nil {
		t.Errorf("second Close must be idempotent, got %v", err)
	}

	// P9.2: the drain is classified as the server's stop, not a provider
	// error — on the WS frame and in the durable events.
	_, frames, _, subID, _ := h.srv.events.connect(tid, 0)
	h.srv.events.unsubscribe(tid, subID)
	var stoppedReason string
	for _, f := range frames {
		if f.Kind == "session_stopped" {
			var pl struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(f.Payload, &pl)
			stoppedReason = pl.Reason
		}
	}
	if stoppedReason != "stopped_by_server_shutdown" {
		t.Errorf("session_stopped reason = %q, want stopped_by_server_shutdown", stoppedReason)
	}
	reopened, rerr := storepkg.New(filepath.Join(h.dataDir, "state.sqlite"))
	if rerr != nil {
		t.Fatalf("reopen store: %v", rerr)
	}
	defer reopened.Close()
	var sawStopped, sawEnded bool
	for _, e := range reopened.ListEvents() {
		pl := map[string]any{}
		_ = json.Unmarshal(e.Payload, &pl)
		switch e.Kind {
		case "session.stopped":
			sawStopped = pl["reason"] == "stopped_by_server_shutdown"
		case "session.ended":
			sawEnded = pl["stopped_by"] == "server_shutdown"
		}
	}
	if !sawStopped || !sawEnded {
		t.Errorf("durable events: session.stopped reason ok=%v, session.ended stopped_by ok=%v; want both", sawStopped, sawEnded)
	}
	if qm, ok := reopened.GetQueuedMessage(queued.ID); !ok || qm.Status != storepkg.QueueStatusPending {
		t.Errorf("queued follow-up = %+v ok=%v; want it still pending after shutdown", qm, ok)
	}

	// Absence-of-side-effect: a launch after Close is refused loudly and
	// takes no running slot.
	_, err := h.srv.launchSession(tid, Session{ThreadID: tid}, "", nil, turnEnv{})
	if err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("launchSession after Close = %v, want a loud shutting-down refusal", err)
	}
	if _, live := h.srv.runningSession(tid); live {
		t.Error("a refused launch must not take the running slot")
	}
}

// TestLaunchSessionRefusedWhileGitBusy pins P9.2 (Opus P2-6): a git write in
// flight on the thread refuses a turn with a loud 409 BEFORE any session row,
// turn row or sessionWG slot exists; and a git op is refused while a turn is
// running or being launched. Release is idempotent and fully clears the mark.
func TestLaunchSessionRefusedWhileGitBusy(t *testing.T) {
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = "http://127.0.0.1:1" // never dialed: the launch is refused first
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "busy"})
	tid := str(th, "id")

	release, err := h.srv.acquireGitBusy(tid, "merge-to-base")
	if err != nil {
		t.Fatalf("acquireGitBusy: %v", err)
	}
	if op := h.srv.gitBusyOp(tid); op != "merge-to-base" {
		t.Fatalf("gitBusyOp = %q", op)
	}
	if _, err := h.srv.acquireGitBusy(tid, "commit"); err == nil ||
		!strings.Contains(err.Error(), "already has a git operation in progress (merge-to-base)") {
		t.Fatalf("second acquire = %v, want the already-in-progress conflict", err)
	}

	// Direct launch.
	_, err = h.srv.launchSession(tid, Session{ThreadID: tid, Status: "running", Task: "x"}, "", nil, turnEnv{})
	want := "thread " + tid + " has a git operation in progress (merge-to-base): wait for it to finish before starting a turn"
	if err == nil || err.Error() != want {
		t.Fatalf("launchSession = %v, want %q", err, want)
	}
	// Through the turn API: a 409, and no transcript residue.
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hello"})
	if code != http.StatusConflict {
		t.Fatalf("POST messages = %d (%v), want 409", code, body)
	}
	if n := len(h.srv.store.ListSessions(tid)); n != 0 {
		t.Errorf("%d session rows after refused launches, want 0", n)
	}
	if n := len(h.srv.store.ListTurns(tid)); n != 0 {
		t.Errorf("%d turn rows after refused launches, want 0", n)
	}
	if _, live := h.srv.runningSession(tid); live {
		t.Error("a refused launch took the running slot")
	}
	drained := make(chan struct{})
	go func() { h.srv.sessionWG.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("a refused launch leaked a sessionWG slot")
	}

	release()
	release() // idempotent: must not clear a later holder's mark
	r2, err := h.srv.acquireGitBusy(tid, "commit")
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	release() // a stale release must not drop r2's mark
	if op := h.srv.gitBusyOp(tid); op != "commit" {
		t.Errorf("gitBusyOp = %q after a stale release, want commit", op)
	}
	r2()
	if op := h.srv.gitBusyOp(tid); op != "" {
		t.Errorf("gitBusyOp = %q after release", op)
	}

	// The converse: a running (or launching) turn refuses a git op.
	h.srv.hostMu.Lock()
	h.srv.runningByThread[tid] = "s_fake"
	h.srv.hostMu.Unlock()
	if _, err := h.srv.acquireGitBusy(tid, "commit"); err == nil || !strings.Contains(err.Error(), "running turn") {
		t.Errorf("acquire during a running turn = %v, want refusal", err)
	}
	h.srv.hostMu.Lock()
	delete(h.srv.runningByThread, tid)
	h.srv.launching[tid] = 1
	h.srv.hostMu.Unlock()
	if _, err := h.srv.acquireGitBusy(tid, "commit"); err == nil || !strings.Contains(err.Error(), "starting a turn") {
		t.Errorf("acquire during a launch = %v, want refusal", err)
	}
	h.srv.hostMu.Lock()
	delete(h.srv.launching, tid)
	h.srv.hostMu.Unlock()
}

// TestShutdownRequeuesPoppedFollowUp pins P9.2 (Opus P2-9): an item popped
// (delivered) just before Close flipped sessionsClosing, whose launch is then
// refused, is restored to pending with loud events — it survives the restart.
func TestShutdownRequeuesPoppedFollowUp(t *testing.T) {
	parked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(func() { parked.CloseClientConnections(); parked.Close() })
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = parked.URL
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "requeue"})
	tid := str(th, "id")

	qm, err := h.srv.store.EnqueueMessage(tid, "do this after", storepkg.QueueModeQueue)
	if err != nil {
		t.Fatal(err)
	}
	next, ok, err := h.srv.store.PopNextQueuedMessage(tid)
	if err != nil || !ok || next.ID != qm.ID {
		t.Fatalf("pop = %+v ok=%v err=%v", next, ok, err)
	}
	// Close begins between the pop and the launch.
	h.srv.hostMu.Lock()
	h.srv.sessionsClosing = true
	h.srv.hostMu.Unlock()

	h.srv.deliverQueuedFollowUp(tid, "s_prev", next, "")

	got, _ := h.srv.store.GetQueuedMessage(qm.ID)
	if got.Status != storepkg.QueueStatusPending || got.Text != "do this after" {
		t.Fatalf("queued item = %+v, want pending with its text", got)
	}
	if n := len(h.srv.store.ListSessions(tid)); n != 0 {
		t.Errorf("%d sessions started during shutdown, want 0", n)
	}
	if n := len(h.srv.store.ListTurns(tid)); n != 0 {
		t.Errorf("%d turn rows left by the refused follow-up, want 0", n)
	}
	if !hasEventKind(h.srv, "turn.followup_requeued_shutdown") {
		t.Error("turn.followup_requeued_shutdown event missing")
	}
	var requeued bool
	_, frames, _, subID, _ := h.srv.events.connect(tid, 0)
	h.srv.events.unsubscribe(tid, subID)
	for _, f := range frames {
		if f.Kind == "queue.updated" && strings.Contains(string(f.Payload), `"action":"requeued"`) {
			requeued = true
		}
	}
	if !requeued {
		t.Error(`queue.updated frame with action "requeued" missing`)
	}
	// Not shutting down: a refused launch for another reason leaves the item
	// delivered (the existing behavior) — the restore is shutdown-only.
}

// [P9.8] (Opus P1-2) A popped (delivered) queue item whose follow-up launch is
// refused for a conflict — here a git operation holding the thread — is
// restored to pending, loudly, instead of staying delivered and lost. Not a
// loop: it waits durably for the next turn end or the operator.
func TestDeliverQueuedFollowUpRequeuesOnGitBusy(t *testing.T) {
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = "http://127.0.0.1:1" // never dialed: the launch is refused first
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "busy-requeue"})
	tid := str(th, "id")

	qm, err := h.srv.store.EnqueueMessage(tid, "after the git op", storepkg.QueueModeQueue)
	if err != nil {
		t.Fatal(err)
	}
	next, ok, err := h.srv.store.PopNextQueuedMessage(tid)
	if err != nil || !ok || next.ID != qm.ID {
		t.Fatalf("pop = %+v ok=%v err=%v", next, ok, err)
	}
	if got, _ := h.srv.store.GetQueuedMessage(qm.ID); got.Status != storepkg.QueueStatusDelivered {
		t.Fatalf("premise: popped item status = %q, want delivered", got.Status)
	}
	release, err := h.srv.acquireGitBusy(tid, "merge-to-base")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	h.srv.deliverQueuedFollowUp(tid, "s_prev", next, "")

	got, _ := h.srv.store.GetQueuedMessage(qm.ID)
	if got.Status != storepkg.QueueStatusPending || got.Text != "after the git op" {
		t.Fatalf("queued item = %+v, want pending with its text (not left delivered)", got)
	}
	if n := len(h.srv.store.ListSessions(tid)); n != 0 {
		t.Errorf("%d sessions started under a git op, want 0", n)
	}
	if n := len(h.srv.store.ListTurns(tid)); n != 0 {
		t.Errorf("%d turn rows left by the refused follow-up, want 0", n)
	}
	var reason string
	for _, e := range h.srv.store.ListEvents() {
		if e.Kind == "turn.followup_requeued" {
			pl := map[string]any{}
			_ = json.Unmarshal(e.Payload, &pl)
			reason, _ = pl["reason"].(string)
		}
	}
	if reason != "git_busy" {
		t.Errorf("turn.followup_requeued reason = %q, want git_busy", reason)
	}
	if hasEventKind(h.srv, "turn.followup_requeued_shutdown") {
		t.Error("a git-busy refusal must not log the shutdown requeue event")
	}
	var requeued bool
	_, frames, _, subID, _ := h.srv.events.connect(tid, 0)
	h.srv.events.unsubscribe(tid, subID)
	for _, f := range frames {
		if f.Kind == "queue.updated" && strings.Contains(string(f.Payload), `"action":"requeued"`) {
			requeued = true
		}
	}
	if !requeued {
		t.Error(`queue.updated frame with action "requeued" missing`)
	}
}

// waitTurnSettled polls until the thread has no running session and its
// session row is terminal, returning the session id.
func waitTurnSettled(t *testing.T, h *testServer, tid string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		sessions := h.srv.store.ListSessions(tid)
		if _, live := h.srv.runningSession(tid); !live && len(sessions) == 1 && sessions[0].FinishedAt != nil {
			return sessions[0].ID
		}
		if time.Now().After(deadline) {
			t.Fatalf("turn never settled; sessions=%+v", sessions)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// durableEventPayload returns the payload of the last durable event of kind.
func durableEventPayload(srv *Server, kind string) (map[string]any, bool) {
	var out map[string]any
	for _, e := range srv.store.ListEvents() {
		if e.Kind == kind {
			out = map[string]any{}
			_ = json.Unmarshal(e.Payload, &out)
		}
	}
	return out, out != nil
}

// [P9.8] (Opus P2-1) A genuine provider error that happens to land while the
// server is closing is NOT a server-shutdown stop: only a context
// cancellation during the drain is. The error stays an error everywhere.
func TestProviderErrorDuringShutdownIsNotClassifiedAsShutdown(t *testing.T) {
	var srvRef atomic.Pointer[Server]
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		// Shutdown has begun (flag only — the run context is NOT cancelled),
		// then the provider fails for its own reasons.
		if s := srvRef.Load(); s != nil {
			s.hostMu.Lock()
			s.sessionsClosing = true
			s.hostMu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"provider rejected the request"}}`))
	}))
	t.Cleanup(provider.Close)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = provider.URL
		cfg.InferenceAPIKey = "test-key"
	})
	srvRef.Store(h.srv)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "provider-error"})
	tid := str(th, "id")

	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "fail please"})
	if code != http.StatusAccepted && code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("start turn: status %d body %v", code, body)
	}
	sid := waitTurnSettled(t, h, tid)
	// The terminal events land just after the session row settles.
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if _, ok := durableEventPayload(h.srv, "session.stopped"); ok {
			break
		}
	}

	_, frames, _, subID, _ := h.srv.events.connect(tid, 0)
	h.srv.events.unsubscribe(tid, subID)
	var reason string
	for _, f := range frames {
		if f.Kind == "session_stopped" {
			var pl struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(f.Payload, &pl)
			reason = pl.Reason
		}
	}
	if reason != "error" {
		t.Errorf("session_stopped reason = %q, want error (a provider fault is not a shutdown stop)", reason)
	}
	if pl, ok := durableEventPayload(h.srv, "session.stopped"); !ok || pl["reason"] != "error" {
		t.Errorf("durable session.stopped = %v ok=%v, want reason error", pl, ok)
	}
	if pl, _ := durableEventPayload(h.srv, "session.ended"); pl["stopped_by"] != nil {
		t.Errorf("durable session.ended stopped_by = %v, want none", pl["stopped_by"])
	}
	ses, _ := h.srv.store.GetSession(sid)
	if ses.Status != "error" || ses.Error == nil || strings.Contains(*ses.Error, "server shutdown") {
		t.Errorf("session row = status %q error %v, want a plain error", ses.Status, ses.Error)
	}
	turns := h.srv.store.ListTurns(tid)
	if len(turns) != 1 || turns[0].State != "error" {
		t.Errorf("turns = %+v, want one in state error", turns)
	}
}

// [P9.8] (Opus P2-1) A cancellation during the drain is the server's stop, and
// the durable rows say so: turn "stopped", session error row marked as the
// server shutdown, turn.ended flagged.
func TestServerShutdownCancelDurableRowsReflectShutdown(t *testing.T) {
	parked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(func() { parked.CloseClientConnections(); parked.Close() })
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = parked.URL
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "shutdown-rows"})
	tid := str(th, "id")
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "park this turn"})
	if code != http.StatusAccepted && code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("start turn: status %d body %v", code, body)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, live := h.srv.runningSession(tid); live {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn never became a running session")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := h.srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := storepkg.New(filepath.Join(h.dataDir, "state.sqlite"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.Close()
	turns := reopened.ListTurns(tid)
	if len(turns) != 1 || turns[0].State != "stopped" {
		t.Errorf("turns = %+v, want one in state stopped", turns)
	}
	sessions := reopened.ListSessions(tid)
	if len(sessions) != 1 || sessions[0].Error == nil || !strings.Contains(*sessions[0].Error, "stopped by server shutdown") {
		t.Errorf("sessions = %+v, want the error row marked as a server-shutdown stop", sessions)
	}
	var sawStopped, sawEnded, sawTurnEnded bool
	for _, e := range reopened.ListEvents() {
		pl := map[string]any{}
		_ = json.Unmarshal(e.Payload, &pl)
		switch e.Kind {
		case "session.stopped":
			sawStopped = pl["reason"] == "stopped_by_server_shutdown"
		case "session.ended":
			sawEnded = pl["stopped_by"] == "server_shutdown"
		case "turn.ended":
			sawTurnEnded = pl["state"] == "stopped" && pl["stopped_by_server_shutdown"] == true
		}
	}
	if !sawStopped || !sawEnded || !sawTurnEnded {
		t.Errorf("durable events: session.stopped=%v session.ended=%v turn.ended=%v; want all", sawStopped, sawEnded, sawTurnEnded)
	}
	// The stopped turn records why it stopped: the server shutdown drain.
	if len(turns) != 1 || turns[0].StopReason == nil || *turns[0].StopReason != "server_restart" {
		t.Errorf("turn stop_reason = %v, want server_restart", turns[0].StopReason)
	}
}

// P1-4 (Wave 3.6): concurrent finishPRWake calls must close prWakeDone exactly
// once without panicking under -race.
func TestFinishPRWakeConcurrentIdempotent(t *testing.T) {
	s := &Server{prWakeDone: make(chan struct{})}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.finishPRWake()
			s.finishPRWake()
		}()
	}
	wg.Wait()
	select {
	case <-s.prWakeDone:
	default:
		t.Fatal("prWakeDone was not closed")
	}
}

// P1-3 (Wave 3.6): a popped (delivered) queued message whose follow-up turn
// fails to launch for a transient/non-conflict error is restored to pending so
// it is never silently dropped.
func TestDeliverQueuedFollowUpRequeuesOnLaunchFailure(t *testing.T) {
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = "http://127.0.0.1:1"
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "launch-fail-requeue"})
	tid := str(th, "id")

	// Force startTurn to fail with a non-conflict error (invalid mode on thread).
	stored, _ := h.srv.store.GetThread(tid)
	stored.AccessMode = "bogus-mode"
	if err := h.srv.store.UpdateThread(stored); err != nil {
		t.Fatal(err)
	}

	qm, err := h.srv.store.EnqueueMessage(tid, "survive launch error", storepkg.QueueModeQueue)
	if err != nil {
		t.Fatal(err)
	}
	next, ok, err := h.srv.store.PopNextQueuedMessage(tid)
	if err != nil || !ok || next.ID != qm.ID {
		t.Fatalf("pop = %+v ok=%v err=%v", next, ok, err)
	}

	h.srv.deliverQueuedFollowUp(tid, "s_prev", next, "")

	got, ok := h.srv.store.GetQueuedMessage(qm.ID)
	if !ok || got.Status != storepkg.QueueStatusPending || got.Text != "survive launch error" {
		t.Fatalf("queued item = %+v (ok=%v), want restored pending", got, ok)
	}
}
