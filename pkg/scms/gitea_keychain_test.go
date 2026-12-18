package scms

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Task 6.4 — Gitea token keychain tests (the 5.4 "until 6" credential
// boundary): env wins, per-host keychain fallback, loud store faults,
// public clones never carry a header.

// newRecordingForge is newFixtureForge with a tap on the Authorization
// header the probe presents (which token the forge actually saw).
func newRecordingForge(t *testing.T, secret string, publicStatus int) (*httptestServer, func() string) {
	t.Helper()
	var mu sync.Mutex
	var lastAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/repos/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		lastAuth = r.Header.Get("Authorization")
		mu.Unlock()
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
	return srv, func() string {
		mu.Lock()
		defer mu.Unlock()
		return lastAuth
	}
}

func TestCanonicalHost(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"Forge.Example.org", "forge.example.org", false},
		{"gitea.lan:3000", "gitea.lan_3000", false},
		{" GITEA.LAN:3000 ", "gitea.lan_3000", false},
		{"", "", true},
		{"host:notaport", "", true},
	}
	for _, tc := range cases {
		got, err := CanonicalHost(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("CanonicalHost(%q) error = %v, wantErr %v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("CanonicalHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestGiteaTokenForHostEnvWins: the env token is what the probe presents —
// the keychain resolver is not even consulted.
func TestGiteaTokenForHostEnvWins(t *testing.T) {
	srv, lastAuth := newRecordingForge(t, "env-tok", 0)
	repo := srv.URL + "/kit/secret"

	consulted := false
	g := &Gitea{
		Token:        "env-tok",
		TokenForHost: func(host string) (string, error) { consulted = true; return "kc-tok", nil },
		Client:       srv.Client(),
	}
	if err := g.Reachable(context.Background(), repo); err != nil {
		t.Fatalf("reachable with the env token: %v", err)
	}
	if lastAuth() != "token env-tok" {
		t.Errorf("probe presented %q, want the env token", lastAuth())
	}
	if consulted {
		t.Error("the keychain resolver must not be consulted when the env token is set")
	}
}

// TestGiteaTokenForHostEnvWinsOverFaultingStore: a faulting credential store
// does not break the env-token path — the resolver is never consulted, so
// the env path still works when the keychain is down.
func TestGiteaTokenForHostEnvWinsOverFaultingStore(t *testing.T) {
	srv, lastAuth := newRecordingForge(t, "env-tok", 0)
	repo := srv.URL + "/kit/secret"

	consulted := false
	g := &Gitea{
		Token:        "env-tok",
		TokenForHost: func(host string) (string, error) { consulted = true; return "", errStoreDown },
		Client:       srv.Client(),
	}
	if err := g.Reachable(context.Background(), repo); err != nil {
		t.Fatalf("the env-token path must work with a faulting store: %v", err)
	}
	if lastAuth() != "token env-tok" {
		t.Errorf("probe presented %q, want the env token", lastAuth())
	}
	if consulted {
		t.Error("a faulting store must not be consulted when the env token is set")
	}
}

// TestGiteaTokenForHostKeychainFallback: no env token — the per-host
// resolver's token is what the probe presents.
func TestGiteaTokenForHostKeychainFallback(t *testing.T) {
	srv, lastAuth := newRecordingForge(t, "kc-tok", 0)
	repo := srv.URL + "/kit/secret"

	g := &Gitea{
		TokenForHost: func(host string) (string, error) { return "kc-tok", nil },
		Client:       srv.Client(),
	}
	if err := g.Reachable(context.Background(), repo); err != nil {
		t.Fatalf("reachable with the keychain token: %v", err)
	}
	if lastAuth() != "token kc-tok" {
		t.Errorf("probe presented %q, want the keychain token", lastAuth())
	}
}

// TestGiteaTokenForHostNoStored: no env token, no stored credential — a
// private repo is a loud error naming both sources, never a silent probe.
func TestGiteaTokenForHostNoStored(t *testing.T) {
	srv, _ := newRecordingForge(t, "kc-tok", 0)
	repo := srv.URL + "/kit/secret"

	g := &Gitea{
		TokenForHost: func(host string) (string, error) { return "", nil },
		Client:       srv.Client(),
	}
	err := g.Reachable(context.Background(), repo)
	if err == nil {
		t.Fatal("a private repo with no credential anywhere must refuse")
	}
	if !strings.Contains(err.Error(), EnvGiteaToken) {
		t.Errorf("error %q must name the env var", err)
	}
	if !strings.Contains(err.Error(), "remember") {
		t.Errorf("error %q must name the remember action", err)
	}
}

// TestGiteaTokenForHostStoreFault: a faulting credential store is loud —
// the error propagates, never a silent public probe.
func TestGiteaTokenForHostStoreFault(t *testing.T) {
	srv, _ := newRecordingForge(t, "kc-tok", 0)
	repo := srv.URL + "/kit/secret"

	g := &Gitea{
		TokenForHost: func(host string) (string, error) { return "", errStoreDown },
		Client:       srv.Client(),
	}
	err := g.Reachable(context.Background(), repo)
	if err == nil {
		t.Fatal("a store fault must refuse")
	}
	if !strings.Contains(err.Error(), "secret service") {
		t.Errorf("error %q must carry the store fault", err)
	}
}

var errStoreDown = errStoreDownType("no secret service")

type errStoreDownType string

func (e errStoreDownType) Error() string { return string(e) }

// TestGiteaCloneKeychainHeader: the keychain token reaches the clone's
// Authorization header for a private repo.
func TestGiteaCloneKeychainHeader(t *testing.T) {
	srv, _ := newRecordingForge(t, "kc-tok", 0)
	repo := srv.URL + "/kit/secret"

	var gotHeader string
	g := &Gitea{
		TokenForHost: func(host string) (string, error) { return "kc-tok", nil },
		Client:       srv.Client(),
		RunClone: func(ctx context.Context, repoURL, dir, authHeader string) error {
			gotHeader = authHeader
			return nil
		},
	}
	if err := g.Clone(context.Background(), repo, t.TempDir()); err != nil {
		t.Fatalf("clone: %v", err)
	}
	if gotHeader != TokenHeader("kc-tok") {
		t.Errorf("clone header = %q, want the keychain token header", gotHeader)
	}
}

// TestGiteaCloneNoStoredPublic: no credential anywhere — a public clone
// proceeds without a header (the pre-6.4 behavior, preserved).
func TestGiteaCloneNoStoredPublic(t *testing.T) {
	srv, _ := newRecordingForge(t, "", http.StatusOK)
	repo := srv.URL + "/kit/public"

	var gotHeader string
	g := &Gitea{
		TokenForHost: func(host string) (string, error) { return "", nil },
		Client:       srv.Client(),
		RunClone: func(ctx context.Context, repoURL, dir, authHeader string) error {
			gotHeader = authHeader
			return nil
		},
	}
	if err := g.Clone(context.Background(), repo, t.TempDir()); err != nil {
		t.Fatalf("public clone: %v", err)
	}
	if gotHeader != "" {
		t.Errorf("public clone header = %q, want empty", gotHeader)
	}
}

// TestGiteaCloneStoreFault: a faulting store at clone time is loud.
func TestGiteaCloneStoreFault(t *testing.T) {
	srv, _ := newRecordingForge(t, "kc-tok", 0)
	repo := srv.URL + "/kit/secret"

	g := &Gitea{
		TokenForHost: func(host string) (string, error) { return "", errStoreDown },
		Client:       srv.Client(),
		RunClone: func(ctx context.Context, repoURL, dir, authHeader string) error {
			t.Error("Clone must not run when the store faults")
			return nil
		},
	}
	if err := g.Clone(context.Background(), repo, t.TempDir()); err == nil {
		t.Fatal("a store fault at clone time must refuse")
	}
}

// TestGiteaCloneStoreFaultPublic: the store is down and the repo is
// public. Clone proceeds with no header. The pod has no D-Bus keyring.
func TestGiteaCloneStoreFaultPublic(t *testing.T) {
	srv, _ := newRecordingForge(t, "", http.StatusOK)
	repo := srv.URL + "/kit/public"

	var gotHeader string
	cloned := false
	g := &Gitea{
		TokenForHost: func(host string) (string, error) { return "", errStoreDown },
		Client:       srv.Client(),
		RunClone: func(ctx context.Context, repoURL, dir, authHeader string) error {
			cloned = true
			gotHeader = authHeader
			return nil
		},
	}
	if err := g.Clone(context.Background(), repo, t.TempDir()); err != nil {
		t.Fatalf("public clone with a down store: %v", err)
	}
	if !cloned {
		t.Fatal("public clone did not run")
	}
	if gotHeader != "" {
		t.Errorf("public clone header = %q, want empty", gotHeader)
	}
}
