package scms

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// --- canonicalization -------------------------------------------------------

func TestCanonicalizeRepoURL(t *testing.T) {
	c, err := CanonicalizeRepoURL("https://forge.example.org/kit/workbench")
	if err != nil {
		t.Fatalf("canonicalize: %v", err)
	}
	if c.Slug() != "forge.example.org/kit/workbench" {
		t.Errorf("slug = %q", c.Slug())
	}
	if c.URL != "https://forge.example.org/kit/workbench" {
		t.Errorf("url = %q", c.URL)
	}
}

func TestCanonicalizeRepoURLVariants(t *testing.T) {
	a, err := CanonicalizeRepoURL("https://forge.example.org/kit/workbench")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{
		"https://forge.example.org/kit/workbench.git",
		"https://FORGE.EXAMPLE.ORG/Kit/Workbench",
		"https://forge.example.org//kit//workbench/",
	} {
		b, err := CanonicalizeRepoURL(v)
		if err != nil {
			t.Errorf("%q: %v", v, err)
			continue
		}
		if b.Slug() != a.Slug() || b.URL != a.URL {
			t.Errorf("%q normalizes to %q/%q, want %q/%q", v, b.Slug(), b.URL, a.Slug(), a.URL)
		}
	}
}

func TestCanonicalizeRepoURLRejects(t *testing.T) {
	for _, raw := range []string{
		"",
		"git@forge.example.org:kit/workbench.git", // ssh: no Phase 4 boundary
		"ssh://git@forge.example.org/kit/workbench",
		"http://forge.example.org/kit/workbench",            // not https
		"https://forge.example.org/kit",                     // no repo
		"https://forge.example.org/a/b/c",                   // too deep
		"https://user:pass@forge.example.org/kit/workbench", // embedded creds
		"https:///kit/workbench",                            // no host
		"https://forge.example.org/../x",                    // unsafe segment
	} {
		if _, err := CanonicalizeRepoURL(raw); err == nil {
			t.Errorf("%q accepted, want rejection", raw)
		}
	}
}

func TestCanonicalizeRepoURLPort(t *testing.T) {
	c, err := CanonicalizeRepoURL("https://gitea.lan:3000/kit/workbench")
	if err != nil {
		t.Fatal(err)
	}
	if c.Slug() != "gitea.lan_3000/kit/workbench" {
		t.Errorf("slug = %q", c.Slug())
	}
}

// --- clone-dir layout -------------------------------------------------------

func TestCloneDir(t *testing.T) {
	c, _ := CanonicalizeRepoURL("https://forge.example.org/kit/workbench")
	dir := CloneDir("/data", c)
	if dir != filepath.Join("/data", "clones", "forge.example.org", "kit", "workbench") {
		t.Errorf("clone dir = %q", dir)
	}
}

// --- Gitea Reachable against TLS fixture forges ------------------------------
//
// httptest.NewTLSServer speaks real HTTPS, so Reachable's https-only probe
// runs unmodified (srv.Client trusts the fixture cert). One fixture plays
// a public repo, one a private repo.

func TestGiteaReachablePublic(t *testing.T) {
	srv := newFixtureForge(t, "", http.StatusOK)
	defer srv.Close()
	g := &Gitea{Client: srv.Client()}
	if err := g.Reachable(context.Background(), srv.URL+"/kit/workbench"); err != nil {
		t.Errorf("public repo reachable: %v", err)
	}
}

func TestGiteaReachablePrivate(t *testing.T) {
	srv := newFixtureForge(t, "s3cr3t", 0)
	defer srv.Close()
	repo := srv.URL + "/kit/secret"

	// No token: a private repo is a loud error, never a silent probe.
	g := &Gitea{Client: srv.Client()}
	if err := g.Reachable(context.Background(), repo); err == nil {
		t.Errorf("private repo without token reachable, want loud error")
	} else if !strings.Contains(err.Error(), EnvGiteaToken) {
		t.Errorf("error %q does not name the token env var", err)
	}
	// Wrong token: loud error.
	g = &Gitea{Token: "wrong", Client: srv.Client()}
	if err := g.Reachable(context.Background(), repo); err == nil {
		t.Errorf("private repo with wrong token reachable, want loud error")
	}
	// Right token: reachable.
	g = &Gitea{Token: "s3cr3t", Client: srv.Client()}
	if err := g.Reachable(context.Background(), repo); err != nil {
		t.Errorf("private repo with token: %v", err)
	}
}

// --- Clone header plumbing: public never carries the token -------------------

func TestGiteaClonePublicNoToken(t *testing.T) {
	srv := newFixtureForge(t, "", http.StatusOK)
	defer srv.Close()
	var gotHeader string
	g := &Gitea{
		Token:  "s3cr3t",
		Client: srv.Client(),
		RunClone: func(ctx context.Context, repoURL, dir, authHeader string) error {
			gotHeader = authHeader
			return nil
		},
	}
	if err := g.Clone(context.Background(), srv.URL+"/kit/workbench", t.TempDir()+"/c"); err != nil {
		t.Fatalf("clone: %v", err)
	}
	if gotHeader != "" {
		t.Errorf("public clone carried Authorization %q: the token leaks into access logs for no reason", gotHeader)
	}
}

func TestGiteaClonePrivateWithToken(t *testing.T) {
	srv := newFixtureForge(t, "s3cr3t", 0)
	defer srv.Close()
	var gotHeader string
	g := &Gitea{
		Token:  "s3cr3t",
		Client: srv.Client(),
		RunClone: func(ctx context.Context, repoURL, dir, authHeader string) error {
			gotHeader = authHeader
			return nil
		},
	}
	if err := g.Clone(context.Background(), srv.URL+"/kit/secret", t.TempDir()+"/c"); err != nil {
		t.Fatalf("clone: %v", err)
	}
	if gotHeader != TokenHeader("s3cr3t") {
		t.Errorf("private clone header = %q, want the token header", gotHeader)
	}
}

// --- git-level seams against fixture bare repos ------------------------------

func TestCloneAndOriginAgainstFixture(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	tmp := t.TempDir()
	// A fixture "remote": a bare repo with one commit.
	origin := filepath.Join(tmp, "origin.git")
	mustGit(t, tmp, "init", "--bare", origin)
	work := filepath.Join(tmp, "work")
	mustGit(t, tmp, "clone", origin, work)
	mustGit(t, work, "config", "user.email", "t@t")
	mustGit(t, work, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(work, "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "add", "f.txt")
	mustGit(t, work, "commit", "-m", "init")

	// Clone via the package seam (no token: public-equivalent).
	dir := filepath.Join(tmp, "clone")
	if err := Clone(context.Background(), origin, dir, ""); err != nil {
		t.Fatalf("clone: %v", err)
	}
	got, err := OriginURL(context.Background(), dir)
	if err != nil {
		t.Fatalf("origin: %v", err)
	}
	if got != origin {
		t.Errorf("origin = %q, want %q", got, origin)
	}
	// The origin is a filesystem path, not an https URL: ValidCloneOrigin
	// falls back to raw comparison (the SSH/previous-life path).
	ok, reason := ValidCloneOrigin(context.Background(), dir, origin)
	if !ok {
		t.Errorf("valid clone rejected: %s", reason)
	}
	bad, reason := ValidCloneOrigin(context.Background(), dir, "https://forge.example.org/kit/other")
	if bad {
		t.Errorf("mismatched origin accepted")
	} else if reason == "" {
		t.Errorf("mismatch gave no reason")
	}
	// A non-repo dir is invalid, loudly reasoned — never a silent re-clone.
	empty := filepath.Join(tmp, "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	if ok, reason := ValidCloneOrigin(context.Background(), empty, origin); ok || reason == "" {
		t.Errorf("non-repo dir accepted (ok=%v reason=%q)", ok, reason)
	}
}

// --- fixtures ----------------------------------------------------------------

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
}
