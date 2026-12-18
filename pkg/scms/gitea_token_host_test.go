package scms

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// The env token is sent to the host it is bound to and to no other. Any
// agent can name a pull-request URL (link_pull_request is a free tool), so
// "any other host" includes one the model chose.
func TestEnvTokenIsNeverSentToAnotherHost(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]string{}
	record := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen[name] = append(seen[name], r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"number":1,"state":"open","title":"t","head":{"ref":"h","sha":"abc"},"base":{"ref":"main"}}`))
		}
	}
	home := httptest.NewTLSServer(record("home"))
	defer home.Close()
	other := httptest.NewTLSServer(record("other"))
	defer other.Close()

	hostOf := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		h, err := CanonicalHost(u.Host)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	g := &Gitea{Token: "env-token-secret", TokenHost: hostOf(home.URL), Client: home.Client()}

	// The bound host has the credential and receives it.
	if has, err := g.HasCredential(context.Background(), home.URL+"/o/r"); err != nil || !has {
		t.Fatalf("bound host: HasCredential = %v, %v, want true", has, err)
	}
	// The stub answers every path with one pull object, so the snapshot's
	// follow-up list calls fail to parse; what matters is what was sent.
	_, _ = g.GetPullSnapshot(context.Background(), home.URL+"/o/r", 1)

	// Another host has no credential, and a snapshot request to it carries none.
	if has, err := g.HasCredential(context.Background(), other.URL+"/o/r"); err != nil || has {
		t.Fatalf("other host: HasCredential = %v, %v, want false", has, err)
	}
	_, _ = g.GetPullSnapshot(context.Background(), other.URL+"/o/r", 1)

	mu.Lock()
	defer mu.Unlock()
	sent := false
	for _, a := range seen["home"] {
		if strings.Contains(a, "env-token-secret") {
			sent = true
		}
	}
	if !sent {
		t.Fatalf("bound host never received the token: %v", seen["home"])
	}
	for _, a := range seen["other"] {
		if strings.Contains(a, "env-token-secret") {
			t.Fatalf("the env token was sent to a host it is not bound to")
		}
	}
}
