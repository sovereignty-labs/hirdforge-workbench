package scms

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Task 9.8 — the read-only open-PR listing (the activity pane's only forge
// surface) and its credential gate. Wire: GET
// /api/v1/repos/<owner>/<repo>/pulls?state=open, Authorization header
// present when a credential resolves (authenticated reads of one's own
// forge are the expected shape — see ListPulls's doc for the difference
// from the clone-time posture). Failures are always errors; only a real
// 200-with-none is an empty list.

func pullsFixture(t *testing.T) (*httptestServer, *[]http.Request) {
	t.Helper()
	var mu sync.Mutex
	reqs := &[]http.Request{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*reqs = append(*reqs, *r.Clone(r.Context()))
		mu.Unlock()
		if r.URL.Path != "/api/v1/repos/kit/demo/pulls" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Header.Get("Authorization") {
		case "token s3cr3t":
			w.Header().Set("content-type", "application/json")
			fmt.Fprint(w, `[{"number":3,"title":"Add the rail","state":"open",`+
				`"html_url":"https://forge.test/kit/demo/pulls/3","created_at":"2026-09-12T10:00:00Z",`+
				`"user":{"login":"kit"}},`+
				`{"number":1,"title":"Docs","state":"open",`+
				`"html_url":"https://forge.test/kit/demo/pulls/1","created_at":"2026-09-10T09:00:00Z",`+
				`"user":{"login":"bot"}}]`)
		case "":
			// Public answer: empty but successful.
			w.Header().Set("content-type", "application/json")
			fmt.Fprint(w, `[]`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, reqs
}

func pullsRepoURL(srv *httptestServer) string { return srv.URL + "/kit/demo" }

func TestListPullsWire(t *testing.T) {
	srv, reqs := pullsFixture(t)
	g := &Gitea{Token: "s3cr3t", Client: srv.Client()}
	pulls, err := g.ListPulls(context.Background(), pullsRepoURL(srv))
	if err != nil {
		t.Fatalf("ListPulls: %v", err)
	}
	if len(pulls) != 2 || pulls[0].Number != 3 || pulls[0].Author != "kit" || pulls[0].WebURL == "" {
		t.Fatalf("pulls = %+v, want the parsed Gitea listing", pulls)
	}
	muSnap(reqs)
	r := muSnap(reqs)[0]
	if r.Method != http.MethodGet || !strings.Contains(r.URL.RawQuery, "state=open") {
		t.Errorf("request = %s %q, want GET ?state=open", r.Method, r.URL)
	}
	if r.Header.Get("Authorization") != "token s3cr3t" {
		t.Errorf("auth header = %q, want the token", r.Header.Get("Authorization"))
	}
}

func TestListPullsNoCredPublicEmpty(t *testing.T) {
	srv, reqs := pullsFixture(t)
	g := &Gitea{Client: srv.Client()} // no env token, no resolver
	pulls, err := g.ListPulls(context.Background(), pullsRepoURL(srv))
	if err != nil {
		t.Fatalf("ListPulls (public): %v", err)
	}
	if len(pulls) != 0 {
		t.Errorf("pulls = %+v, want the empty listing", pulls)
	}
	if h := muSnap(reqs)[0].Header.Get("Authorization"); h != "" {
		t.Errorf("a credential-less read must present no header, got %q", h)
	}
}

func TestListPullsRejectedIsLoud(t *testing.T) {
	srv, _ := pullsFixture(t)
	g := &Gitea{Token: "wrong", Client: srv.Client()}
	_, err := g.ListPulls(context.Background(), pullsRepoURL(srv))
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("err = %v, want the loud rejection", err)
	}
}

func TestHasCredential(t *testing.T) {
	env := &Gitea{Token: "s3cr3t"}
	ok, err := env.HasCredential(context.Background(), "https://forge.test/kit/demo")
	if err != nil || !ok {
		t.Fatalf("env token: (%v, %v), want true", ok, err)
	}
	none := &Gitea{}
	ok, err = none.HasCredential(context.Background(), "https://forge.test/kit/demo")
	if err != nil || ok {
		t.Fatalf("no credential: (%v, %v), want false", ok, err)
	}
	storeFault := &Gitea{TokenForHost: func(string) (string, error) { return "", errors.New("keychain down") }}
	if _, err := storeFault.HasCredential(context.Background(), "https://forge.test/kit/demo"); err == nil {
		t.Fatal("a store fault must be an error, not a false")
	}
}

func muSnap(reqs *[]http.Request) []http.Request {
	// pullsFixture's internal mutex guards appends; a single-request test
	// snapshots after the call returned, so no append can be in flight.
	return *reqs
}
