package main

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A transcript runs to megabytes, so the route gzips it for a client that
// accepts gzip, and sends it plain to one that does not.
func TestTranscriptIsGzippedOnlyWhenAccepted(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	tid := str(h.createThread(str(proj, "id"), nil), "id")
	url := h.ts.URL + "/api/v1/threads/" + tid + "/messages"

	get := func(acceptEncoding string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Setting the header by hand turns off the client's own
		// transparent gzip handling, so the test sees the wire form.
		req.Header.Set("Accept-Encoding", acceptEncoding)
		resp, err := h.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		return resp
	}

	resp := get("gzip, deflate, br")
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := resp.Header.Get("Vary"); got != "Accept-Encoding" {
		t.Errorf("Vary = %q, want Accept-Encoding", got)
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	var view map[string]any
	if err := json.NewDecoder(zr).Decode(&view); err != nil {
		t.Fatalf("gzipped body is not the JSON view: %v", err)
	}
	resp.Body.Close()
	if view["thread_id"] != tid {
		t.Errorf("thread_id = %v, want %s", view["thread_id"], tid)
	}

	for _, ae := range []string{"identity", "gzip;q=0", "br"} {
		resp := get(ae)
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Errorf("Accept-Encoding %q: Content-Encoding = %q, want none", ae, got)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var plain map[string]any
		if err := json.Unmarshal(raw, &plain); err != nil || plain["thread_id"] != tid {
			t.Errorf("Accept-Encoding %q: body is not the plain JSON view (%v)", ae, err)
		}
	}
}

func TestAcceptsGzip(t *testing.T) {
	for ae, want := range map[string]bool{
		"":                    false,
		"gzip":                true,
		"GZIP":                true,
		"deflate, gzip;q=0.5": true,
		"gzip;q=0":            false,
		"gzip; q=0.0":         false,
		"br":                  false,
		"x-gzip-ish":          false,
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Accept-Encoding", ae)
		if got := acceptsGzip(r); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", ae, got, want)
		}
	}
}
