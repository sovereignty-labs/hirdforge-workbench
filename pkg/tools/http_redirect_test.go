package tools

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A redirect to another host is not followed: the policy judged one URL,
// and the second host was never asked about. A redirect on the same host is.
func TestHTTPToolDoesNotFollowRedirectsToAnotherHost(t *testing.T) {
	var otherHits atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		_, _ = w.Write([]byte("OTHER-HOST-BODY"))
	}))
	defer other.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, other.URL+"/secret", http.StatusFound)
		case "/local":
			http.Redirect(w, r, "/landed", http.StatusFound)
		case "/landed":
			_, _ = w.Write([]byte("SAME-HOST-BODY"))
		}
	}))
	defer origin.Close()

	// httptest servers bind loopback; the SSRF guard (P1-1) blocks loopback by
	// default, so this redirect test opts in explicitly.
	tool := NewHTTPTool()
	tool.AllowPrivateNetwork = true
	res := tool.Execute(map[string]interface{}{"url": origin.URL + "/away"})
	if strings.Contains(res.Output, "OTHER-HOST-BODY") || otherHits.Load() != 0 {
		t.Fatalf("the redirect to another host was followed (hits=%d):\n%s", otherHits.Load(), res.Output)
	}
	if !strings.Contains(res.Output, "HTTP 302") || !strings.Contains(res.Output, "was not followed") || !strings.Contains(res.Output, other.URL+"/secret") {
		t.Fatalf("want the 302 with its Location and a not-followed note, got: error=%q output=%q", res.Error, res.Output)
	}

	res = tool.Execute(map[string]interface{}{"url": origin.URL + "/local"})
	if !strings.Contains(res.Output, "SAME-HOST-BODY") {
		t.Fatalf("a same-host redirect should be followed, got: error=%q output=%q", res.Error, res.Output)
	}
}

type recordingTransport struct{ urls []string }

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.urls = append(r.urls, req.URL.String())
	return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{}, Body: http.NoBody, Request: req}, nil
}

// The request goes to the URL that was asked for — and, when held, approved.
// An https URL for an in-cluster service name is not quietly sent as http.
func TestHTTPToolRequestsTheURLItWasGiven(t *testing.T) {
	rec := &recordingTransport{}
	tool := NewHTTPTool()
	tool.Client = &http.Client{Transport: rec}
	for _, u := range []string{
		"https://gitea-http.gitea.svc:3000/api/v1/version",
		"https://api.default.svc.cluster.local/healthz",
		"https://example.com/svc/thing",
	} {
		if res := tool.Execute(map[string]interface{}{"url": u}); res.Error != "" {
			t.Fatalf("%s: %s", u, res.Error)
		}
	}
	want := []string{
		"https://gitea-http.gitea.svc:3000/api/v1/version",
		"https://api.default.svc.cluster.local/healthz",
		"https://example.com/svc/thing",
	}
	if strings.Join(rec.urls, " ") != strings.Join(want, " ") {
		t.Fatalf("requested %v, want exactly %v", rec.urls, want)
	}
}
