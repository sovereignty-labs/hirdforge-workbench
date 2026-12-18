package scms

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// httptestServer is httptest.Server renamed for doc-legibility in the
// fixture helpers below.
type httptestServer = httptest.Server

// newFixtureForge serves a Gitea-shaped /api/v1/repos/:owner/:repo probe.
// token=="" with publicStatus: every repo answers publicStatus to
// unauthenticated probes (StatusOK = public forge). token!=secret:
// unauthenticated probes 404 (private forge); the probe with
// "Authorization: token <secret>" answers 200. Anything else is a loud
// non-200, so a wrong token is distinguishable from a missing one.
func newFixtureForge(t *testing.T, secret string, publicStatus int) *httptestServer {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/repos/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if secret == "" {
			w.WriteHeader(publicStatus)
			return
		}
		if r.Header.Get("Authorization") == "token "+secret {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}
