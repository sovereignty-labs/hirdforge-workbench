package forge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// --- P1-4: oversized response rejection ------------------------------------------

// TestForgeProviderRejectsOversizedBody drives a provider whose server
// returns more than maxResponseBytes; the call must fail explicitly rather
// than silently truncate the JSON.
func TestForgeProviderRejectsOversizedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"number":1,"title":"` + strings.Repeat("x", maxResponseBytes) + `"}`))
	}))
	t.Cleanup(srv.Close)

	p, err := New(Config{Kind: KindGitea, BaseURL: srv.URL, Token: "synthetic"}) // synthetic, not a real token
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err = p.GetPullRequest(ctx, RepoRef{Scheme: "http", Host: hostOf(t, srv), Owner: "o", Repo: "r"}, 1)
	if err == nil {
		t.Fatal("oversized body accepted")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected explicit oversized-body error, got: %v", err)
	}
}

// A body just under the cap still parses fine.
func TestForgeProviderAcceptsBodyUnderCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"number":1,"title":"small","state":"open"}`))
	}))
	t.Cleanup(srv.Close)

	p, err := New(Config{Kind: KindGitea, BaseURL: srv.URL, Token: "synthetic"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pr, err := p.GetPullRequest(ctx, RepoRef{Scheme: "http", Host: hostOf(t, srv), Owner: "o", Repo: "r"}, 1)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if pr.Number != 1 {
		t.Fatalf("unexpected PR: %+v", pr)
	}
}

func hostOf(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	return strings.TrimPrefix(srv.URL, "http://")
}

// --- P1-5: URL parsing guards ------------------------------------------------------

func TestParseRepoURLHostConfusion(t *testing.T) {
	// Userinfo is split on the FIRST '@' (RFC 3986 authority grammar): the
	// host is what url.Parse says it is — never an attacker-chosen confusion
	// host, and the embedded password never rides along.
	cases := []struct {
		url  string
		host string
	}{
		{"https://user@host@evil.com/owner/repo", "evil.com"},
		{"https://evil.com@github.com/owner/repo.git", "github.com"},
		{"https://user:secret@github.com/owner/repo.git", "github.com"},
	}
	for _, c := range cases {
		ref, err := ParseRepoURL(c.url)
		if err != nil {
			t.Fatalf("ParseRepoURL(%q): %v", c.url, err)
		}
		if ref.Host != c.host {
			t.Fatalf("ParseRepoURL(%q) host = %q, want %q", c.url, ref.Host, c.host)
		}
		if strings.Contains(ref.CanonicalURL(), "secret") || strings.Contains(ref.CanonicalURL(), ":secret@") {
			t.Fatalf("canonical URL leaks credential: %q", ref.CanonicalURL())
		}
	}
}

func TestParseBaseURLRejectsUserinfo(t *testing.T) {
	for _, bad := range []string{
		"https://user:pass@git.example.com",
		"https://evil@github.com",
	} {
		if _, err := parseBaseURL(bad); err == nil {
			t.Fatalf("parseBaseURL accepted %q", bad)
		}
	}
	if _, err := parseBaseURL("https://git.example.com"); err != nil {
		t.Fatalf("parseBaseURL rejected a clean URL: %v", err)
	}
}
