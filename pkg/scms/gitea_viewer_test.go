package scms

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Production resolves credentials per host (OS keychain TokenForHost / git
// credential CredentialForHost) with TokenHost left "", and a single server
// may face several forges. GetViewer must take the host from repoURL, not
// from the env-token binding — otherwise viewer_login stays empty and the
// UI shows an Approve button that 422s.
func TestGetViewerResolvesHostFromRepoURL(t *testing.T) {
	var gotAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/user" {
			http.Error(w, "nope", http.StatusNotFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"login":"kit"}`))
	}))
	defer srv.Close()

	// TokenHost is "" (no env token): only the per-host store knows kit's
	// token, keyed by the repo's host.
	g := &Gitea{
		Client: srv.Client(),
		TokenForHost: func(host string) (string, error) {
			if host == "" {
				t.Errorf("TokenForHost asked for empty host")
			}
			return "secret-token", nil
		},
	}
	// The server's own https URL, as a real forge URL looks.
	repoURL := srv.URL + "/kit/demo"

	login, err := g.GetViewer(context.Background(), repoURL)
	if err != nil || login != "kit" {
		t.Fatalf("GetViewer = %q, %v, want kit, nil", login, err)
	}
	if gotAuth != "token secret-token" {
		t.Errorf("Authorization header = %q, want token secret-token", gotAuth)
	}

	// Cache hit: a second call serves the same entry without a new request
	// (keyed by host+token, so it must still hit).
	gotAuth = ""
	if login, err := g.GetViewer(context.Background(), repoURL); err != nil || login != "kit" || gotAuth != "" {
		t.Fatalf("cached GetViewer = %q, %v (auth re-sent: %q), want kit, nil, no re-request", login, err, gotAuth)
	}
}

// An http:// repo URL (dev forges / httptest) must keep its scheme, and a
// no-repoURL call falls back to TokenHost, returning "" when that is unset
// too.
func TestGetViewerSchemeAndFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"login":"kit"}`))
	}))
	defer srv.Close()

	g := &Gitea{
		Client:       srv.Client(),
		TokenForHost: func(string) (string, error) { return "tok", nil },
	}
	login, err := g.GetViewer(context.Background(), srv.URL+"/kit/demo")
	if err != nil || login != "kit" {
		t.Fatalf("http repoURL GetViewer = %q, %v, want kit, nil", login, err)
	}

	// No repoURL and no TokenHost: graceful "".
	g2 := &Gitea{TokenForHost: func(string) (string, error) { return "tok", nil }}
	if login, err := g2.GetViewer(context.Background(), ""); err != nil || login != "" {
		t.Fatalf("no-host GetViewer = %q, %v, want \"\", nil", login, err)
	}
}
