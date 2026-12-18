// Wave 3.5 Fix PR A: same-origin screen on POST/DELETE /api/v1/session.
package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSessionSameOriginCheck(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		origin  string
		wantErr bool
	}{
		{"no origin allowed", "localhost:7777", "", false},
		{"same origin allowed", "localhost:7777", "http://localhost:7777", false},
		{"same origin case-insensitive host match", "localhost:7777", "http://LOCALHOST:7777", false},
		{"cross origin rejected", "localhost:7777", "http://evil.example:7777", true},
		{"malformed origin rejected", "localhost:7777", "not-a-url", true},
		{"scheme ignored: host:port match is same origin", "localhost:7777", "https://localhost:7777", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/v1/session", nil)
			r.Host = c.host
			if c.origin != "" {
				r.Header.Set("Origin", c.origin)
			}
			err := sameOriginCheck(r)
			if (err != nil) != c.wantErr {
				t.Fatalf("sameOriginCheck(host=%q origin=%q) err = %v, wantErr %v", c.host, c.origin, err, c.wantErr)
			}
		})
	}
}

func TestSessionEndpointRejectsCrossOriginPost(t *testing.T) {
	const tok = "ORIGIN-SCREEN-TOKEN"
	h := newTestServerWithToken(t, tok)

	// Same-origin browser sign-in still works.
	res, err := http.Post(h.ts.URL+"/api/v1/session", "application/json", strings.NewReader(`{"token":"`+tok+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("same-origin sign-in: status = %d, want 204", res.StatusCode)
	}

	// Cross-origin fetch with an Origin header is refused with 403.
	res, err = http.Post(h.ts.URL+"/api/v1/session", "application/json", strings.NewReader(`{"token":"`+tok+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	req, err := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/session", strings.NewReader(`{"token":"`+tok+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://evil.example.com")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST: status = %d, want 403", res.StatusCode)
	}

	// Cross-origin DELETE is refused too.
	req, err = http.NewRequest(http.MethodDelete, h.ts.URL+"/api/v1/session", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "http://evil.example.com")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin DELETE: status = %d, want 403", res.StatusCode)
	}

	// No Origin header (CLI/curl) passes the screen — wrong token gives 401, not 403.
	res, err = http.DefaultClient.Post(h.ts.URL+"/api/v1/session", "application/json", strings.NewReader(`{"token":"nope"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode == http.StatusForbidden {
		t.Fatal("originless client must not be rejected by the origin screen")
	}
}
