package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// A WS handshake against an unknown thread must fail as plain HTTP JSON
// before any upgrade (never an HTML 404, never a half-open socket).
func TestWSUnknownThreadIsPlainJSON404(t *testing.T) {
	h := newTestServerWith(t, nil)

	resp, err := http.Get(h.ts.URL + "/api/v1/threads/t_999/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	var body apiErrorBody
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("404 must be JSON: %v", err)
	}
	if body.Code != "not_found" {
		t.Errorf("code = %q, want not_found", body.Code)
	}
}

// The snapshot frame reflects a running session: current thread + session
// state as of the connection (contract: reconnect gets state, not replay).
func TestWSSnapshotReflectsRunningSession(t *testing.T) {
	repo := newCommittedRepo(t)
	args, _ := json.Marshal(map[string]string{"path": "f.txt", "content": "x\n"})
	stub := newStubModel(t, 2, // hold the session mid-run
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: string(args)},
		}}},
		scriptedReply{content: "never reached"},
	)
	defer stub.unblock()

	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "x"})
	sid := str(ses, "id")
	if sid == "" {
		t.Fatalf("session start failed: %v", ses)
	}
	// Settle the held session before temp-dir cleanup touches the worktree.
	t.Cleanup(func() {
		h.reqJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/stop", nil)
		waitTerminal(t, h, sid)
	})

	// Connect only after the session started: the snapshot must carry it.
	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	f := readWSFrame(t, conn, 10*time.Second)
	if f.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", f.Kind)
	}
	var snap payloadSnapshot
	mustJSON(t, f.Payload, &snap)
	if snap.Thread.ID != tid {
		t.Errorf("snapshot thread = %+v", snap.Thread)
	}
	if snap.Session == nil || snap.Session.ID != sid {
		t.Fatalf("snapshot must carry the running session %s, got %+v", sid, snap.Session)
	}
	if snap.Session.Status != "running" && snap.Session.Status != "stopping" {
		t.Errorf("snapshot session status = %q, want live", snap.Session.Status)
	}
}

// TestEventsWSCheckOriginReverseProxyAndDesktop verifies that /events
// WebSocket upgrades succeed behind TLS-terminating reverse proxies (where
// r.TLS == nil and Origin uses https://, with or without :443 port or
// X-Forwarded-Host / Forwarded / PublicURL) and from built-in desktop WebView
// origins, while strictly rejecting cross-origin pages (Origin: https://evil.example)
// with 403 even when an Authorization bearer header is present.
func TestEventsWSCheckOriginReverseProxyAndDesktop(t *testing.T) {
	const testToken = "ws-origin-test-token"
	h := newTestServerWith(t, func(c *Config) {
		c.Token = testToken
		c.PublicURL = "https://public.workbench.example.test"
	})
	code, proj := h.reqJSONAuth(http.MethodPost, "/api/v1/projects", map[string]any{"path": newCommittedRepo(t)}, testToken)
	if code != http.StatusCreated {
		t.Fatalf("open project: status=%d body=%v", code, proj)
	}
	code, th := h.reqJSONAuth(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{"title": "Proxy WS Origin"}, testToken)
	if code != http.StatusCreated {
		t.Fatalf("create thread: status=%d body=%v", code, th)
	}
	tid := str(th, "id")
	wsURL := "ws" + strings.TrimPrefix(h.ts.URL, "http") + "/api/v1/threads/" + tid + "/events"

	cases := []struct {
		name    string
		headers http.Header
		wantOK  bool
	}{
		{
			name: "reverse proxy TLS same host (r.TLS == nil)",
			headers: http.Header{
				"Host":          []string{"workbench.example.test"},
				"Origin":        []string{"https://workbench.example.test"},
				"Authorization": []string{"Bearer " + testToken},
			},
			wantOK: true,
		},
		{
			name: "reverse proxy TLS default :443 port mismatch",
			headers: http.Header{
				"Host":          []string{"workbench.example.test:443"},
				"Origin":        []string{"https://workbench.example.test"},
				"Authorization": []string{"Bearer " + testToken},
			},
			wantOK: true,
		},
		{
			name: "reverse proxy X-Forwarded-Host with upstream Host",
			headers: http.Header{
				"X-Forwarded-Host": []string{"workbench.example.test, internal-proxy"},
				"Origin":           []string{"https://workbench.example.test"},
				"Authorization":    []string{"Bearer " + testToken},
			},
			wantOK: true,
		},
		{
			name: "reverse proxy RFC 7239 Forwarded host=",
			headers: http.Header{
				"Forwarded":     []string{`for=192.0.2.1;proto=https;host="workbench.example.test"`},
				"Origin":        []string{"https://workbench.example.test"},
				"Authorization": []string{"Bearer " + testToken},
			},
			wantOK: true,
		},
		{
			name: "configured PublicURL host matches Origin",
			headers: http.Header{
				"Origin":        []string{"https://public.workbench.example.test"},
				"Authorization": []string{"Bearer " + testToken},
			},
			wantOK: true,
		},
		{
			name: "desktop WebView tauri://localhost",
			headers: http.Header{
				"Origin":        []string{"tauri://localhost"},
				"Authorization": []string{"Bearer " + testToken},
			},
			wantOK: true,
		},
		{
			name: "desktop WebView https://tauri.localhost",
			headers: http.Header{
				"Origin":        []string{"https://tauri.localhost"},
				"Authorization": []string{"Bearer " + testToken},
			},
			wantOK: true,
		},
		{
			name: "non-browser client without Origin",
			headers: http.Header{
				"Authorization": []string{"Bearer " + testToken},
			},
			wantOK: true,
		},
		{
			name: "cross-origin attacker rejected 403 even with Bearer token",
			headers: http.Header{
				"Host":             []string{"workbench.example.test"},
				"X-Forwarded-Host": []string{"workbench.example.test"},
				"Origin":           []string{"https://evil.example"},
				"Authorization":    []string{"Bearer " + testToken},
			},
			wantOK: false,
		},
		{
			name: "host suffix spoof rejected 403",
			headers: http.Header{
				"Host":          []string{"workbench.example.test"},
				"Origin":        []string{"https://workbench.example.test.evil.example"},
				"Authorization": []string{"Bearer " + testToken},
			},
			wantOK: false,
		},
		{
			name: "null origin rejected 403",
			headers: http.Header{
				"Origin":        []string{"null"},
				"Authorization": []string{"Bearer " + testToken},
			},
			wantOK: false,
		},
		{
			name: "foreign tauri origin rejected 403",
			headers: http.Header{
				"Origin":        []string{"tauri://evil.example"},
				"Authorization": []string{"Bearer " + testToken},
			},
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, resp, err := websocket.DefaultDialer.Dial(wsURL, tc.headers)
			if tc.wantOK {
				if err != nil {
					t.Fatalf("expected WS upgrade to succeed, got resp=%+v err=%v", resp, err)
				}
				conn.Close()
				return
			}
			if err == nil {
				conn.Close()
				t.Fatalf("expected WS upgrade to be rejected with 403, got success")
			}
			if resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 Forbidden, got resp=%+v err=%v", resp, err)
			}
		})
	}
}

// TestStaleTerminalThreadSessionReconciled pins that a thread whose
// threads.live_session still points at an already-terminal session (e.g.
// status "finished") never serializes as running on ListThreads, GetThread,
// or the /events WS snapshot, and that POST /sessions/{id}/stop heals the
// stale DB pointer alongside returning 409.
func TestStaleTerminalThreadSessionReconciled(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	pid := str(proj, "id")
	th := h.createThread(pid, map[string]any{"title": "Stale Session Thread"})
	tid := str(th, "id")

	ses, err := h.srv.store.CreateSession(storepkg.Session{
		ThreadID: tid,
		Status:   "finished",
		Task:     "already done",
		Model:    "test-model",
		Mode:     "standard",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	seedStale := func() {
		if err := h.srv.store.SetThreadSession(tid, storepkg.SessionSummary{
			ID:        ses.ID,
			Status:    "running",
			StartedAt: ses.StartedAt,
			Model:     ses.Model,
		}); err != nil {
			t.Fatalf("SetThreadSession: %v", err)
		}
	}

	// 1. ListThreads reconciles stale running summary to null and heals DB.
	seedStale()
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads")
	if code != http.StatusOK {
		t.Fatalf("list threads: status=%d body=%v", code, list)
	}
	found := false
	for _, m := range list {
		if str(m, "id") == tid {
			found = true
			if m["session"] != nil {
				t.Fatalf("ListThreads serialized stale terminal session: %+v", m["session"])
			}
		}
	}
	if !found {
		t.Fatalf("thread %s not in ListThreads response", tid)
	}
	if storedTh, _ := h.srv.store.GetThread(tid); storedTh.Session != nil {
		t.Fatalf("expected DB live_session to be healed after ListThreads, got %+v", storedTh.Session)
	}

	// 2. GetThread reconciles stale running summary to null.
	seedStale()
	code, got := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid, nil)
	if code != http.StatusOK {
		t.Fatalf("get thread: status=%d body=%v", code, got)
	}
	if got["session"] != nil {
		t.Fatalf("GetThread serialized stale terminal session: %+v", got["session"])
	}

	// 3. /events WS snapshot reconciles stale running summary to null.
	seedStale()
	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	frame := readWSFrame(t, conn, 5*time.Second)
	if frame.Kind != "snapshot" {
		t.Fatalf("first frame = %q, want snapshot", frame.Kind)
	}
	var snap payloadSnapshot
	mustJSON(t, frame.Payload, &snap)
	if snap.Thread.Session != nil || snap.Session != nil {
		t.Fatalf("WS snapshot carried stale terminal session: thread.session=%+v session=%+v", snap.Thread.Session, snap.Session)
	}

	// 4. POST /sessions/{id}/stop returns 409 and heals stale live_session.
	seedStale()
	code, stopBody := h.reqJSON(http.MethodPost, "/api/v1/sessions/"+ses.ID+"/stop", nil)
	if code != http.StatusConflict {
		t.Fatalf("stop terminal session: status=%d want 409 (body=%v)", code, stopBody)
	}
	if !strings.Contains(str(stopBody, "error"), "is already terminal") {
		t.Fatalf("stop error = %q, want 'is already terminal'", str(stopBody, "error"))
	}
	if storedTh, _ := h.srv.store.GetThread(tid); storedTh.Session != nil {
		t.Fatalf("expected DB live_session to be healed after Stop 409, got %+v", storedTh.Session)
	}
}

// TestCheckWSOriginUnit exercises checkWSOriginWithPublicURL directly in-process
// (no TCP listener required) across reverse-proxy TLS, default-port, X-Forwarded-Host,
// Forwarded, PublicURL, desktop WebView, and hostile cross-origin inputs.
func TestCheckWSOriginUnit(t *testing.T) {
	const pubURL = "https://public.workbench.example.test"
	cases := []struct {
		name      string
		host      string
		headers   map[string]string
		publicURL string
		want      bool
	}{
		{
			name:    "TLS reverse proxy same host (r.TLS == nil)",
			host:    "workbench.example.test",
			headers: map[string]string{"Origin": "https://workbench.example.test"},
			want:    true,
		},
		{
			name:    "TLS reverse proxy default :443 port stripped",
			host:    "workbench.example.test:443",
			headers: map[string]string{"Origin": "https://workbench.example.test"},
			want:    true,
		},
		{
			name:    "HTTP default :80 port stripped",
			host:    "workbench.example.test:80",
			headers: map[string]string{"Origin": "http://workbench.example.test"},
			want:    true,
		},
		{
			name: "X-Forwarded-Host matches Origin when proxy rewrites Host",
			host: "workbench:7777",
			headers: map[string]string{
				"Origin":           "https://workbench.example.test",
				"X-Forwarded-Host": "workbench.example.test, proxy.internal",
			},
			want: true,
		},
		{
			name: "RFC 7239 Forwarded host= matches Origin",
			host: "127.0.0.1:7777",
			headers: map[string]string{
				"Origin":    "https://workbench.example.test",
				"Forwarded": `for=192.0.2.1;proto=https;host="workbench.example.test"`,
			},
			want: true,
		},
		{
			name:      "PublicURL host matches Origin",
			host:      "127.0.0.1:7777",
			headers:   map[string]string{"Origin": "https://public.workbench.example.test"},
			publicURL: pubURL,
			want:      true,
		},
		{
			name:    "desktop WebView tauri://localhost allowed",
			host:    "workbench.example.test",
			headers: map[string]string{"Origin": "tauri://localhost"},
			want:    true,
		},
		{
			name:    "desktop WebView https://tauri.localhost allowed",
			host:    "workbench.example.test",
			headers: map[string]string{"Origin": "https://tauri.localhost"},
			want:    true,
		},
		{
			name:    "desktop WebView http://tauri.localhost allowed",
			host:    "workbench.example.test",
			headers: map[string]string{"Origin": "http://tauri.localhost"},
			want:    true,
		},
		{
			name: "missing Origin allowed for non-browser clients",
			host: "workbench.example.test",
			want: true,
		},
		{
			name: "cross-origin https://evil.example rejected",
			host: "workbench.example.test",
			headers: map[string]string{
				"Origin":           "https://evil.example",
				"X-Forwarded-Host": "workbench.example.test",
			},
			publicURL: pubURL,
			want:      false,
		},
		{
			name:    "host suffix spoof rejected",
			host:    "workbench.example.test",
			headers: map[string]string{"Origin": "https://workbench.example.test.evil.example"},
			want:    false,
		},
		{
			name:    "origin with path rejected",
			host:    "workbench.example.test",
			headers: map[string]string{"Origin": "https://workbench.example.test/evil"},
			want:    false,
		},
		{
			name:    "null origin rejected",
			host:    "workbench.example.test",
			headers: map[string]string{"Origin": "null"},
			want:    false,
		},
		{
			name:    "foreign tauri host rejected",
			host:    "workbench.example.test",
			headers: map[string]string{"Origin": "tauri://evil.example"},
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/api/v1/threads/t_1/events", nil)
			req.Host = tc.host
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			got := checkWSOriginWithPublicURL(req, tc.publicURL)
			if got != tc.want {
				t.Fatalf("checkWSOriginWithPublicURL() = %v, want %v (host=%q headers=%v)", got, tc.want, tc.host, tc.headers)
			}
		})
	}
}

// TestReconcileStaleTerminalSessionUnit verifies in-process (no TCP sockets)
// that annotateThread, annotateThreads, HTTP handlers, and stopSession all
// clear stale terminal thread.session rows cleanly.
func TestReconcileStaleTerminalSessionUnit(t *testing.T) {
	srv, err := NewServer(Config{
		Addr:    "127.0.0.1:0",
		DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	proj, err := srv.store.CreateProject(storepkg.Project{
		Name:      "reconcile-demo",
		Path:      t.TempDir(),
		IsGitRepo: false,
	})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	th, err := srv.store.CreateThread(storepkg.Thread{
		ProjectID: proj.ID,
		Title:     "Stale Unit Thread",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	ses, err := srv.store.CreateSession(storepkg.Session{
		ThreadID: th.ID,
		Status:   "finished",
		Task:     "done",
		Model:    "test-model",
		Mode:     "standard",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	seedStale := func() {
		if err := srv.store.SetThreadSession(th.ID, storepkg.SessionSummary{
			ID:        ses.ID,
			Status:    "running",
			StartedAt: ses.StartedAt,
			Model:     ses.Model,
		}); err != nil {
			t.Fatalf("SetThreadSession: %v", err)
		}
	}

	// 1. annotateThread clears stale terminal session and heals DB.
	seedStale()
	raw, _ := srv.store.GetThread(th.ID)
	ann := srv.annotateThread(raw)
	if ann.Session != nil {
		t.Fatalf("annotateThread returned stale terminal session: %+v", ann.Session)
	}
	if healed, _ := srv.store.GetThread(th.ID); healed.Session != nil {
		t.Fatalf("DB live_session not healed by annotateThread: %+v", healed.Session)
	}

	// 2. annotateThreads clears stale terminal session in list responses.
	seedStale()
	th2, err := srv.store.CreateThread(storepkg.Thread{ProjectID: proj.ID, Title: "Sibling"})
	if err != nil {
		t.Fatalf("CreateThread sibling: %v", err)
	}
	_ = th2
	list := srv.annotateThreads(srv.store.ListThreads(proj.ID))
	for _, item := range list {
		if item.ID == th.ID && item.Session != nil {
			t.Fatalf("annotateThreads returned stale terminal session: %+v", item.Session)
		}
	}

	// 3. HTTP GET /api/v1/threads/{id} returns session: null.
	seedStale()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/threads/"+th.ID, nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET thread status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["session"] != nil {
		t.Fatalf("HTTP GET thread serialized stale session: %+v", got["session"])
	}

	// 4. stopSession returns 409 conflict AND heals stale live_session.
	seedStale()
	_, stopErr := srv.stopSession(context.Background(), ses.ID)
	if stopErr == nil || !strings.Contains(stopErr.Error(), "is already terminal") {
		t.Fatalf("stopSession err = %v, want 'is already terminal'", stopErr)
	}
	if healed, _ := srv.store.GetThread(th.ID); healed.Session != nil {
		t.Fatalf("DB live_session not healed by stopSession: %+v", healed.Session)
	}
}
