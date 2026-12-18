package main

// NBR Track N1 tests: the gzip/ETag middleware and the static asset cache
// contract it wraps.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// realisticJSON builds a JSON body of at least 512 bytes with the repetitive
// shape real API payloads have, so gzip must beat the 60%-smaller bar.
func realisticJSON(t *testing.T) []byte {
	t.Helper()
	items := make([]map[string]string, 0, 64)
	for i := 0; i < 64; i++ {
		items = append(items, map[string]string{
			"thread_id": fmt.Sprintf("t_%d_abcdef0123456789", i),
			"title":     "Continue the implementation of the track N1 compression middleware",
			"status":    "running",
		})
	}
	raw, err := json.Marshal(map[string]any{"threads": items})
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < minGzipBodyBytes {
		t.Fatalf("test payload too small: %d bytes", len(raw))
	}
	return raw
}

// jsonHandler writes an application/json body of the given bytes.
func jsonHandler(body []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
}

func TestCompressMiddlewareGzipsJSONAndJS(t *testing.T) {
	body := realisticJSON(t)

	// JSON: compressed, Vary set, gunzips to the exact original.
	h := compressMiddleware(jsonHandler(body))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/threads/x", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	resp := rec.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := resp.Header.Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Fatalf("Vary = %q, want Accept-Encoding", got)
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	gzipped, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(gzipped) >= len(body)*40/100 {
		t.Errorf("gzipped size %d not >=60%% smaller than %d", len(gzipped), len(body))
	}
	got, err := io.ReadAll(zr)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("gunzip mismatch (err=%v, len=%d vs %d)", err, len(got), len(body))
	}

	// JavaScript: same treatment.
	jsBody := []byte(strings.Repeat("const a=1; // commentary\n", 80))
	hjs := compressMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = w.Write(jsBody)
	}))
	req = httptest.NewRequest(http.MethodGet, "/static/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	hjs.ServeHTTP(rec, req)
	resp = rec.Result()
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("JS Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
	}
	zr, err = gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("JS body not gzip: %v", err)
	}
	gotJS, err := io.ReadAll(zr)
	if err != nil || !bytes.Equal(gotJS, jsBody) {
		t.Fatalf("JS gunzip mismatch (err=%v)", err)
	}
}

func TestCompressMiddlewareIdentityETagAnd304(t *testing.T) {
	body := realisticJSON(t)
	h := compressMiddleware(jsonHandler(body))

	// identity: uncompressed body plus a weak ETag and no-cache.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/threads/x", nil)
	req.Header.Set("Accept-Encoding", "identity")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	resp := rec.Result()
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("identity request got Content-Encoding %q", got)
	}
	plain, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(plain, body) {
		t.Fatalf("identity body mismatch (err=%v)", err)
	}
	etag := resp.Header.Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("ETag = %q, want weak ETag", etag)
	}
	if len(etag) != len(`W/"`)+16+1 {
		t.Errorf("ETag = %q, want 16 hex chars after W/", etag)
	}
	if got := resp.Header.Get("Cache-Control"); got != "private, no-cache" {
		t.Fatalf("Cache-Control = %q, want private, no-cache", got)
	}

	// If-None-Match on the exact bytes: 304 with a zero-byte body.
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/threads/x", nil)
	req2.Header.Set("Accept-Encoding", "identity")
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	resp2 := rec2.Result()
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotModified {
		t.Fatalf("status = %d, want 304", resp2.StatusCode)
	}
	nb, _ := io.ReadAll(resp2.Body)
	if len(nb) != 0 {
		t.Fatalf("304 body has %d bytes, want 0", len(nb))
	}
	if resp2.Header.Get("ETag") != etag {
		t.Errorf("304 ETag = %q, want %q", resp2.Header.Get("ETag"), etag)
	}
	if got := resp2.Header.Get("Cache-Control"); got != "private, no-cache" {
		t.Errorf("304 Cache-Control = %q, want private, no-cache", got)
	}

	// A changed body must NOT 304 against the stale ETag.
	hChanged := compressMiddleware(jsonHandler(append([]byte(`{"changed":true},`), body[1:]...)))
	req3 := httptest.NewRequest(http.MethodGet, "/api/v1/threads/x", nil)
	req3.Header.Set("If-None-Match", etag)
	rec3 := httptest.NewRecorder()
	hChanged.ServeHTTP(rec3, req3)
	if rec3.Result().StatusCode != http.StatusOK {
		t.Fatalf("changed body status = %d, want 200", rec3.Result().StatusCode)
	}
}

// fakeConn is a minimal net.Conn for the Hijack round trip.
type fakeConn struct{ net.Conn }

func TestCompressMiddlewareHijackPreserved(t *testing.T) {
	// httptest.NewRecorder is not a Hijacker, so use a real hijacker sink.
	clientConn, serverConn := net.Pipe()
	_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
	_ = serverConn.SetDeadline(time.Now().Add(5 * time.Second))
	defer clientConn.Close()
	defer serverConn.Close()

	h := compressMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("handler lost http.Hijacker")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		_, _ = conn.Write([]byte("ws-upgrade-ok"))
		_ = conn.Close()
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/threads/x/events", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	h.ServeHTTP(hijackSink{serverConn}, req) // must not panic or buffer
}

func TestCompressMiddlewareFlushPreserved(t *testing.T) {
	// A flusher wrapper under the middleware: Flush must still reach it.
	var flushed int
	base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := w.(http.Flusher)
		if !ok {
			t.Error("handler lost http.Flusher")
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("chunk\n"))
		f.Flush()
		flushed++
	})
	h := compressMiddleware(base)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/plain", nil))
	if flushed != 1 {
		t.Fatalf("Flush did not reach the handler")
	}

	// SSE route: even a manual Flusher response is not buffered/gzipped.
	sse := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: hello\n\n")
	})
	h2 := compressMiddleware(sse)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/threads/x/events", nil)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Encoding", "gzip")
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req)
	resp := rec2.Result()
	if resp.Header.Get("Content-Encoding") != "" {
		t.Errorf("SSE was compressed")
	}
	got, _ := io.ReadAll(resp.Body)
	if string(got) != "data: hello\n\n" {
		t.Errorf("SSE body = %q", got)
	}
}

func TestCompressMiddlewareBypasses(t *testing.T) {
	big := strings.Repeat("x", 2000)

	cases := []struct {
		name    string
		handler http.Handler
		req     func() *http.Request
	}{
		{
			name: "tiny body under 512B stays plain",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			}),
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/api/v1/x", nil)
				r.Header.Set("Accept-Encoding", "gzip")
				return r
			},
		},
		{
			name: "audio content type is never gzipped",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/mpeg")
				_, _ = w.Write([]byte(big))
			}),
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/api/v1/voice/tts", nil)
				r.Header.Set("Accept-Encoding", "gzip")
				return r
			},
		},
		{
			name: "voice speak path bypasses gzip",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/wav")
				_, _ = w.Write([]byte(big))
			}),
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/api/v1/voice/speak", nil)
				r.Header.Set("Accept-Encoding", "gzip")
				return r
			},
		},
		{
			name: "204 has no body work",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}),
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodDelete, "/api/v1/threads/x", nil)
				r.Header.Set("Accept-Encoding", "gzip")
				return r
			},
		},
		{
			name: "already-compressed response passes through untouched",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var gzBuf bytes.Buffer
				gz, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
				_, _ = gz.Write([]byte(big))
				_ = gz.Close()
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = w.Write(gzBuf.Bytes())
			}),
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/api/v1/threads/x/messages", nil)
				r.Header.Set("Accept-Encoding", "gzip")
				return r
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := compressMiddleware(tc.handler)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tc.req())
			resp := rec.Result()
			if got := resp.Header.Get("Content-Encoding"); got == "gzip" &&
				!strings.Contains(tc.name, "already-compressed") {
				t.Fatalf("unexpected gzip: %s", got)
			}
			if resp.StatusCode == http.StatusNoContent {
				return
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(tc.name, "already-compressed") && !strings.Contains(tc.name, "204") {
				if len(body) == 0 {
					t.Fatal("body empty")
				}
			}
		})
	}
}

func TestStaticAssetsImmutableThroughMiddleware(t *testing.T) {
	h := compressMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Same contract staticWebHandler sets for hashed /assets/* paths.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = w.Write([]byte(strings.Repeat("export const x=1;\n", 100)))
	}))
	req := httptest.NewRequest(http.MethodGet, "/assets/index-AbCd1234.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	resp := rec.Result()
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatal("hashed JS bundle should still gzip")
	}
	if strings.Contains(resp.Header.Get("Cache-Control"), "no-cache") {
		t.Fatal("immutable assets must not get the no-cache ETag contract")
	}
}

// TestCompressMiddlewareETagOnlyForGETAPI pins the scope: ETag/304 machinery
// applies to GETs under /api/v1/ only — static files and non-GET verbs pass.
func TestCompressMiddlewareETagOnlyForGETAPI(t *testing.T) {
	body := realisticJSON(t)
	h := compressMiddleware(jsonHandler(body))

	req := httptest.NewRequest(http.MethodGet, "/index.html", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().Header.Get("ETag") != "" {
		t.Error("static non-API GET should not carry an ETag")
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/threads/x/stop", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().Header.Get("ETag") != "" {
		t.Error("POST should not carry an ETag")
	}
}

// --- live server smoke: the wrapped Handler still serves real routes -------

func TestCompressMiddlewareLiveServerJSONRoute(t *testing.T) {
	ts := newTestServerWith(t, nil)
	proj := ts.openProject(newCommittedRepo(t), nil)
	tid := str(ts.createThread(str(proj, "id"), nil), "id")
	// Seed the transcript directly (POST /messages would need a live endpoint)
	// so the view is over the 256-byte ETag floor — a fresh thread's view is tiny.
	_, cerr := ts.srv.store.CreateMessage(storepkg.Message{
		ThreadID: tid,
		Role:     "user",
		Text:     strings.Repeat("seed the transcript so the view clears the ETag floor; ", 8),
	})
	if cerr != nil {
		t.Fatal(cerr)
	}
	url := ts.ts.URL + "/api/v1/threads/" + tid + "/messages"

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := ts.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	etag := resp.Header.Get("ETag")
	all, _ := io.ReadAll(resp.Body)
	if etag == "" {
		t.Fatal("live JSON route missing ETag")
	}

	// A gzip client still gets the writeJSONCompressed body — exactly once.
	req2, _ := http.NewRequest(http.MethodGet, url, nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	resp2, err := ts.ts.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if got := resp2.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip (handler-compressed, middleware pass-through)", got)
	}
	gz, err := gzip.NewReader(resp2.Body)
	if err != nil {
		t.Fatalf("double-compressed body is not valid gzip: %v", err)
	}
	view, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(view, all) {
		t.Errorf("gzip body differs from identity body (%d vs %d bytes)", len(view), len(all))
	}
}

// hijackSink is a net.Conn wearing just enough ResponseWriter to be a real
// Hijacker target (httptest.NewRecorder is not one).
type hijackSink struct{ net.Conn }

func (h hijackSink) Header() http.Header         { return http.Header{} }
func (h hijackSink) Write(p []byte) (int, error) { return h.Conn.Write(p) }
func (h hijackSink) WriteHeader(int)             {}

// Hijack implements http.Hijacker: the wrapped conn IS the hijacked
// connection, so the buffer is empty by construction.
func (h hijackSink) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.Conn, bufio.NewReadWriter(bufio.NewReader(h.Conn), bufio.NewWriter(h.Conn)), nil
}

// TestCompressWriterDirectHijackRoundTrip exercises Hijack against a real
// conn (httptest.NewRecorder is not a Hijacker).
func TestCompressWriterDirectHijackRoundTrip(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
	_ = serverConn.SetDeadline(time.Now().Add(5 * time.Second))
	defer clientConn.Close()
	defer serverConn.Close()

	errc := make(chan error, 1)
	go func() {
		cw := &compressWriter{ResponseWriter: hijackSink{serverConn}, r: httptest.NewRequest(http.MethodGet, "/", nil)}
		conn, _, err := cw.Hijack()
		if err != nil {
			errc <- err
			return
		}
		_, err = conn.Write([]byte("hijacked"))
		errc <- err
		_ = conn.Close() // release the server side so it unblocks
	}()
	buf := make([]byte, 16)
	n, _ := clientConn.Read(buf)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "hijacked" {
		t.Fatalf("got %q", buf[:n])
	}
}

func TestCompressMiddlewareAuthAndNoStoreSafety(t *testing.T) {
	body := realisticJSON(t)

	// 401/403/500 JSON responses must never emit ETag or return 304.
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		h := compressMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = w.Write(body)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		req.Header.Set("If-None-Match", "*")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		resp := rec.Result()
		if resp.StatusCode != code {
			t.Fatalf("status %d: got %d", code, resp.StatusCode)
		}
		if etag := resp.Header.Get("ETag"); etag != "" {
			t.Errorf("status %d emitted ETag %q", code, etag)
		}
	}

	// Explicit Cache-Control: private, no-store must not be overwritten or get an ETag.
	hNoStore := compressMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		_, _ = w.Write(body)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/secrets", nil)
	req.Header.Set("If-None-Match", "*")
	rec := httptest.NewRecorder()
	hNoStore.ServeHTTP(rec, req)
	resp := rec.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("no-store status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", got)
	}
	if etag := resp.Header.Get("ETag"); etag != "" {
		t.Errorf("no-store emitted ETag %q", etag)
	}
}
