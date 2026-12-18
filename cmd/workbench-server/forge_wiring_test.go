package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/forge"
	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

// Wave A1, Track A1: the universal forge wiring (pkg/forge routing, kind-
// scoped env tokens, the forgeAdapter scmspkg.Forge surface, and the review
// fetch ref) exercised against httptest forges that speak GitHub REST v3 and
// GitLab REST v4 wire shapes. The legacy Gitea paths are covered by the
// existing gitpanel / pr_monitor / workspace tests, which must stay green.

// newForgeTestServer builds a Server with the test seam armed: API calls are
// rewritten to base (the httptest server URL).
func newForgeTestServer(t *testing.T, base string) *Server {
	t.Helper()
	srv, err := NewServer(Config{
		Addr:         "127.0.0.1:0",
		DataDir:      t.TempDir(),
		Models:       []string{"test-model"},
		DefaultModel: "test-model",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.forgeTestBase = base
	if base != "" {
		srv.forgeTestClient = srv.forgeTestBaseHTTPClient(base)
	}
	return srv
}

// githubForge is an httptest server speaking GitHub REST v3.
type githubForge struct {
	*httptest.Server
	authHeader string
	mergeBody  map[string]any
	seen       []string
}

func newGitHubForge(t *testing.T) *githubForge {
	t.Helper()
	gf := &githubForge{}
	gf.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gf.authHeader = r.Header.Get("Authorization")
		gf.seen = append(gf.seen, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls":
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 9, "html_url": "https://github.com/o/r/pull/9",
				"title": payload["title"], "state": "open", "draft": false,
				"created_at": "2026-05-06T12:00:00Z",
				"user":       map[string]any{"login": "alice"},
				"head":       map[string]any{"ref": payload["head"], "sha": "abc123def456"},
				"base":       map[string]any{"ref": payload["base"]},
				"mergeable":  true,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/repos/o/r/pulls/9/merge":
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			gf.mergeBody = payload
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"sha":"deadbeef"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/9":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 9, "html_url": "https://github.com/o/r/pull/9",
				"title": "Wire GitHub", "state": "open", "draft": false,
				"created_at": "2026-05-06T12:00:00Z",
				"user":       map[string]any{"login": "alice"},
				"head":       map[string]any{"ref": "feat", "sha": "abc123def456"},
				"base":       map[string]any{"ref": "main"},
				"mergeable":  true,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/status/abc123def456":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": "success",
				"statuses": []any{map[string]any{
					"context": "ci/build", "state": "success",
					"description": "all good", "target_url": "https://ci.example.com/1",
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/check-runs/abc123def456":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"check_runs": []any{map[string]any{"name": "lint", "status": "completed", "conclusion": "success", "output": map[string]any{"title": "lint ok"}}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/9/comments":
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"id": 101, "body": "looks good", "created_at": "2026-05-06T12:05:00Z", "user": map[string]any{"login": "bob"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/9/reviews":
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"id": 202, "body": "approved", "state": "APPROVED", "submitted_at": "2026-05-06T12:06:00Z", "user": map[string]any{"login": "bob"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gf.Close)
	return gf
}

// gitlabForge is an httptest server speaking GitLab REST v4.
type gitlabForge struct {
	*httptest.Server
	privToken string
}

func newGitLabForge(t *testing.T) *gitlabForge {
	t.Helper()
	gf := &gitlabForge{}
	gf.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gf.privToken = r.Header.Get("PRIVATE-TOKEN")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/projects/group/proj/merge_requests":
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 7, "iid": 4, "web_url": "https://gitlab.com/group/proj/-/merge_requests/4",
				"title": payload["title"], "state": "opened", "draft": false,
				"merge_status":  "can_be_merged",
				"source_branch": payload["source_branch"], "target_branch": payload["target_branch"],
				"sha": "beef1234cafe5678", "created_at": "2026-05-06T12:00:00Z",
				"author": map[string]any{"username": "carol"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/projects/group/proj/merge_requests/4":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 7, "iid": 4, "web_url": "https://gitlab.com/group/proj/-/merge_requests/4",
				"title": "Wire GitLab", "state": "opened", "draft": false,
				"merge_status": "can_be_merged", "source_branch": "feat", "target_branch": "main",
				"sha": "beef1234cafe5678", "created_at": "2026-05-06T12:00:00Z",
				"author": map[string]any{"username": "carol"},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v4/projects/group/proj/pipelines"):
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"id": 55, "status": "success", "ref": "feat"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/projects/group/proj/pipelines/55/jobs":
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"id": 1, "name": "test", "status": "success"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/projects/group/proj/merge_requests/4/notes":
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"id": 303, "body": "nice", "created_at": "2026-05-06T12:05:00Z", "system": false, "author": map[string]any{"username": "dave"}},
				map[string]any{"id": 304, "body": "system event", "created_at": "2026-05-06T12:06:00Z", "system": true, "author": map[string]any{"username": "gitlab"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gf.Close)
	return gf
}

// TestForgeWiringGitHubCreatePull: a github.com repo routes through pkg/forge
// (REST v3), the GITHUB_TOKEN env rides as a Bearer credential, and the PR is
// created with the right wire payload.
func TestForgeWiringGitHubCreatePull(t *testing.T) {
	gh := newGitHubForge(t)
	t.Setenv("GITHUB_TOKEN", "ghp_wiringtest")
	srv := newForgeTestServer(t, gh.URL)

	ctx := context.Background()
	pull, routed, err := srv.forgeCreatePull(ctx, "https://github.com/o/r.git", scmspkg.PullRequest{
		Title: "Wire GitHub", Body: "body", Head: "feat", Base: "main",
	})
	if !routed {
		t.Fatal("github.com repo must route through pkg/forge")
	}
	if err != nil {
		t.Fatalf("forgeCreatePull: %v", err)
	}
	if pull.Number != 9 || pull.State != "open" || pull.WebURL != "https://github.com/o/r/pull/9" {
		t.Errorf("created pull = %+v, want number 9 / open / github URL", pull)
	}
	if pull.Author != "alice" {
		t.Errorf("author = %q, want alice", pull.Author)
	}
	if !strings.HasPrefix(gh.authHeader, "Bearer ") || !strings.Contains(gh.authHeader, "ghp_wiringtest") {
		t.Errorf("Authorization header = %q, want a Bearer credential", gh.authHeader)
	}
}

// TestForgeWiringGitHubMerge: the merge action rides through the adapter to
// PUT /repos/<o>/<r>/pulls/<n>/merge with the merge method defaulted.
func TestForgeWiringGitHubMerge(t *testing.T) {
	gh := newGitHubForge(t)
	t.Setenv("GITHUB_TOKEN", "ghp_wiringtest")
	srv := newForgeTestServer(t, gh.URL)

	ctx := context.Background()
	ref, _ := forge.ParseRepoURL("https://github.com/o/r")
	a := &forgeAdapter{prov: mustForgeProvider(t, srv, "https://github.com/o/r"), ref: ref, srv: srv}
	if err := a.ActOnPullRequest(ctx, "https://github.com/o/r", 9, scmspkg.PullActionRequest{
		Action: "merge", Body: "Ship it", DeleteBranch: true,
	}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if gh.mergeBody == nil {
		t.Fatal("merge endpoint was never called")
	}
	if gh.mergeBody["merge_method"] != "merge" || gh.mergeBody["delete_branch"] != true || gh.mergeBody["commit_title"] != "Ship it" {
		t.Errorf("merge payload = %v, want merge_method=merge delete_branch=true commit_title=Ship it", gh.mergeBody)
	}
}

// TestForgeWiringGitHubSnapshot: the PR monitor's snapshot path polls the
// GitHub PR, check runs / commit statuses, and issue comments + reviews.
func TestForgeWiringGitHubSnapshot(t *testing.T) {
	gh := newGitHubForge(t)
	t.Setenv("GITHUB_TOKEN", "ghp_wiringtest")
	srv := newForgeTestServer(t, gh.URL)

	ctx := context.Background()
	ref, _ := forge.ParseRepoURL("https://github.com/o/r")
	a := &forgeAdapter{prov: mustForgeProvider(t, srv, "https://github.com/o/r"), ref: ref, srv: srv}
	snap, err := a.GetPullSnapshot(ctx, "https://github.com/o/r", 9)

	if err != nil {
		t.Fatalf("GetPullSnapshot: %v", err)
	}
	if snap.Number != 9 || snap.State != "open" || snap.HeadSHA != "abc123def456" {
		t.Errorf("snapshot = %+v, want #9 open with head abc123def456", snap)
	}
	if snap.CIState != forge.CISuccess {
		t.Errorf("CIState = %q, want %q", snap.CIState, forge.CISuccess)
	}
	if len(snap.Checks) < 2 {
		t.Errorf("checks = %+v, want the commit status and the check run", snap.Checks)
	}
	if len(snap.Comments) != 2 {
		t.Errorf("comments = %+v, want the issue comment and the review", snap.Comments)
	}
	if snap.MaxCommentID != 101 || snap.MaxReviewID != 202 {
		t.Errorf("max comment/review IDs = %d/%d, want 101/202", snap.MaxCommentID, snap.MaxReviewID)
	}
}

// TestForgeWiringGitLabCreateMR: a gitlab.com repo routes through pkg/forge
// (REST v4) and the GITLAB_TOKEN env rides as PRIVATE-TOKEN.
func TestForgeWiringGitLabCreateMR(t *testing.T) {
	gl := newGitLabForge(t)
	t.Setenv("GITLAB_TOKEN", "glt_ok_wiringtest")
	srv := newForgeTestServer(t, gl.URL)

	ctx := context.Background()
	pull, routed, err := srv.forgeCreatePull(ctx, "https://gitlab.com/group/proj.git", scmspkg.PullRequest{
		Title: "Wire GitLab", Body: "body", Head: "feat", Base: "main",
	})
	if !routed {
		t.Fatal("gitlab.com repo must route through pkg/forge")
	}
	if err != nil {
		t.Fatalf("forgeCreatePull: %v", err)
	}
	if pull.Number != 4 || pull.State != "open" || pull.WebURL == "" {
		t.Errorf("created MR = %+v, want iid 4 / open", pull)
	}
	if pull.Author != "carol" {
		t.Errorf("author = %q, want carol", pull.Author)
	}
	if gl.privToken != "glt_ok_wiringtest" {
		t.Errorf("PRIVATE-TOKEN header = %q, want the GITLAB_TOKEN", gl.privToken)
	}
}

// TestForgeWiringGitLabSnapshot: the monitor's snapshot polls the MR, its
// pipeline and jobs, and the MR notes (system events filtered).
func TestForgeWiringGitLabSnapshot(t *testing.T) {
	gl := newGitLabForge(t)
	t.Setenv("GITLAB_TOKEN", "glt_ok_wiringtest")
	srv := newForgeTestServer(t, gl.URL)

	ctx := context.Background()
	ref, _ := forge.ParseRepoURL("https://gitlab.com/group/proj")
	a := &forgeAdapter{prov: mustForgeProvider(t, srv, "https://gitlab.com/group/proj"), ref: ref, srv: srv}
	snap, err := a.GetPullSnapshot(ctx, "https://gitlab.com/group/proj", 4)
	if err != nil {
		t.Fatalf("GetPullSnapshot: %v", err)
	}
	if snap.Number != 4 || snap.State != "open" || snap.HeadSHA != "beef1234cafe5678" {
		t.Errorf("snapshot = %+v, want !4 open with head beef1234cafe5678", snap)
	}
	if snap.CIState != forge.CISuccess {
		t.Errorf("CIState = %q, want %q", snap.CIState, forge.CISuccess)
	}
	if len(snap.Checks) != 2 {
		t.Errorf("checks = %+v, want the pipeline and its one job", snap.Checks)
	}
	if len(snap.Comments) != 1 || snap.Comments[0].Body != "nice" {
		t.Errorf("comments = %+v, want the one human note (system event filtered)", snap.Comments)
	}
	if snap.MaxCommentID != 303 {
		t.Errorf("max comment ID = %d, want 303", snap.MaxCommentID)
	}
}

// TestForgeWiringTokenEnvScoping: tokens never cross forge kinds — a
// GITHUB_TOKEN alone gives no credential to a GitLab host, a GITLAB_TOKEN
// alone gives none to GitHub, and the HIRDFORGE_WORKBENCH_<KIND>_TOKEN pair
// is honored only for its own kind.
func TestForgeWiringTokenEnvScoping(t *testing.T) {
	ctx := context.Background()
	srv := newForgeTestServer(t, "")
	// This test asserts the ENV scoping in isolation; the credential-store
	// fallback (keychain, git store) is covered by
	// TestForgeWiringStoredCredentialFallback / ...GitCredentialsFallback.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "gitconfig"))
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITLAB_TOKEN", "")
	srv.keychain = nil

	t.Setenv("GITHUB_TOKEN", "ghp_only")
	t.Setenv("GITLAB_TOKEN", "")
	t.Setenv("HIRDFORGE_WORKBENCH_GITHUB_TOKEN", "")
	t.Setenv("HIRDFORGE_WORKBENCH_GITLAB_TOKEN", "")
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Kind: forge.KindGitHub, Host: "github.com", Owner: "o", Repo: "r"}); err != nil || tok != "ghp_only" {
		t.Errorf("github token = %q (err %v), want ghp_only", tok, err)
	}
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Kind: forge.KindGitLab, Host: "gitlab.com", Owner: "group", Repo: "proj"}); err != nil || tok != "" {
		t.Errorf("gitlab must NOT see GITHUB_TOKEN, got %q (err %v)", tok, err)
	}
	// Gitea with no credential store answers no credential; the legacy path
	// stays reachable (no routing for a public forge URL without a host pin).
	srv.forge = nil
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitea, forge.RepoRef{Kind: forge.KindGitea, Host: "gitea.com", Owner: "o", Repo: "r"}); err != nil || tok != "" {
		t.Errorf("gitea with no forge must NOT see GITHUB_TOKEN, got %q (err %v)", tok, err)
	}
	srv.forge = &fakeForge{cred: true}

	t.Setenv("GITLAB_TOKEN", "glt_only")
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Kind: forge.KindGitLab, Host: "gitlab.com", Owner: "group", Repo: "proj"}); err != nil || tok != "glt_only" {
		t.Errorf("gitlab token = %q (err %v), want glt_only", tok, err)
	}
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Kind: forge.KindGitHub, Host: "github.com", Owner: "o", Repo: "r"}); err != nil || tok != "ghp_only" {
		t.Errorf("github must keep its own token, got %q (err %v)", tok, err)
	}

	t.Setenv("GITHUB_TOKEN", "")
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Kind: forge.KindGitHub, Host: "github.com", Owner: "o", Repo: "r"}); err != nil || tok != "" {
		t.Errorf("github token after unset = %q (err %v), want \"\"", tok, err)
	}

	// The deployment-scoped pair is host-pinned.
	t.Setenv("HIRDFORGE_WORKBENCH_GITLAB_TOKEN", "glt_scoped")
	t.Setenv("HIRDFORGE_WORKBENCH_GITLAB_HOST", "gl.example.com")
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Kind: forge.KindGitLab, Host: "gl.example.com", Owner: "g", Repo: "p"}); err != nil || tok != "glt_scoped" {
		t.Errorf("scoped gitlab token = %q (err %v), want glt_scoped", tok, err)
	}
	t.Setenv("GITLAB_TOKEN", "")
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Kind: forge.KindGitLab, Host: "other.example.com", Owner: "g", Repo: "p"}); err != nil || tok != "" {
		t.Errorf("scoped pair must not ride to a foreign host, got %q (err %v)", tok, err)
	}
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Kind: forge.KindGitLab, Host: "gl.example.com", Owner: "g", Repo: "p"}); err != nil || tok != "" {
		t.Errorf("github must NOT see the gitlab scoped token, got %q (err %v)", tok, err)
	}
}

// TestForgeWiringGitLabTokenNeverStray: GITLAB_TOKEN (and the scoped
// HIRDFORGE_WORKBENCH_GITLAB_TOKEN without a host pin) NEVER reaches an
// arbitrary or Gitea host — gitlab.com is the only unpinned destination, and a
// self-hosted host needs an exact HIRDFORGE_WORKBENCH_GITLAB_HOST pin. The
// routeForge/probe path likewise refuses to probe an undeclared host at all.
func TestForgeWiringGitLabTokenNeverStray(t *testing.T) {
	ctx := context.Background()
	srv := newForgeTestServer(t, "")
	srv.forge = &fakeForge{cred: true}

	t.Setenv("GITLAB_TOKEN", "glt_never_stray")
	t.Setenv("HIRDFORGE_WORKBENCH_GITLAB_TOKEN", "")
	t.Setenv("HIRDFORGE_WORKBENCH_GITLAB_HOST", "")
	t.Setenv("GITHUB_TOKEN", "")

	// The alias token rides ONLY to gitlab.com.
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Kind: forge.KindGitLab, Host: "gitlab.com", Owner: "g", Repo: "p"}); err != nil || tok != "glt_never_stray" {
		t.Errorf("gitlab.com token = %q (err %v), want glt_never_stray", tok, err)
	}
	for _, host := range []string{"github.com", "gitea.com", "forgejo.org", "evil.example.com", "gl.example.com"} {
		tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Kind: forge.KindGitLab, Host: host, Owner: "g", Repo: "p"})
		if err != nil || tok != "" {
			t.Errorf("GITLAB_TOKEN must NEVER reach %s, got %q (err %v)", host, tok, err)
		}
	}
	// The scoped token without a host pin rides only to gitlab.com (the
	// bare-public-host form); self-hosted needs the explicit pin.
	t.Setenv("GITLAB_TOKEN", "")
	t.Setenv("HIRDFORGE_WORKBENCH_GITLAB_TOKEN", "glt_scoped_bare")
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Kind: forge.KindGitLab, Host: "gitlab.com", Owner: "g", Repo: "p"}); err != nil || tok != "glt_scoped_bare" {
		t.Errorf("scoped unpinned gitlab.com token = %q (err %v)", tok, err)
	}
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Kind: forge.KindGitLab, Host: "git.internal.example.com", Owner: "g", Repo: "p"}); err != nil || tok != "" {
		t.Errorf("scoped unpinned token must not reach a self-hosted host, got %q (err %v)", tok, err)
	}
	// An undeclared host never triggers the /api/v4/version probe either: no
	// HIRDFORGE_WORKBENCH_GITLAB_HOST pin, no probe, no GitLab routing.
	if srv.forgeIsGitLabHost(ctx, "git.internal.example.com") {
		t.Error("forgeIsGitLabHost must not probe an undeclared host")
	}
	// An exact host pin enables both the token and the probe for that host.
	t.Setenv("HIRDFORGE_WORKBENCH_GITLAB_TOKEN", "glt_pinned")
	t.Setenv("HIRDFORGE_WORKBENCH_GITLAB_HOST", "git.internal.example.com")
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Kind: forge.KindGitLab, Host: "git.internal.example.com", Owner: "g", Repo: "p"}); err != nil || tok != "glt_pinned" {
		t.Errorf("pinned gitlab token = %q (err %v), want glt_pinned", tok, err)
	}
}

// --- keychain / git-credential fallback (host-matched) ------------------------

// TestForgeWiringStoredCredentialFallback: a github.com / gitlab.com
// credential in Workbench's keychain (account = the canonical host) resolves
// for the matching kind, NEVER for the other kind or an unrelated host, and
// NEVER rides to a Gitea kind (the keychain fallback bypasses s.forge, so a
// fake/mock Gitea cannot leak its token). Env tokens keep precedence.
func TestForgeWiringStoredCredentialFallback(t *testing.T) {
	ctx := context.Background()
	srv := newForgeTestServer(t, "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "gitconfig"))
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	// Ambient machine tokens (the dev box really has them) would mask the
	// stored-credential fallback under test.
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITLAB_TOKEN", "")
	srv.keychain = &fakeKeychain{m: map[string]string{
		"github.com": "ghp_stored",
		"gitlab.com": "glt_stored",
	}}
	// A Gitea-answering forge whose token lives ONLY in s.forge must never
	// leak to github.com / gitlab.com through the fallback.
	srv.forge = &fakeForge{cred: true, header: "Authorization: token gitea-secret"}

	t.Setenv("HIRDFORGE_WORKBENCH_GITHUB_TOKEN", "")
	t.Setenv("HIRDFORGE_WORKBENCH_GITLAB_TOKEN", "")

	if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Host: "github.com", Owner: "o", Repo: "r"}); err != nil || tok != "ghp_stored" {
		t.Errorf("github.com stored token = %q (err %v), want ghp_stored", tok, err)
	}
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Host: "gitlab.com", Owner: "g", Repo: "p"}); err != nil || tok != "glt_stored" {
		t.Errorf("gitlab.com stored token = %q (err %v), want glt_stored", tok, err)
	}
	for _, host := range []string{"gitlab.com", "gitea.com", "forgejo.org", "evil.example.com"} {
		if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Host: host, Owner: "o", Repo: "r"}); err != nil || tok != "" {
			t.Errorf("github.com credential must NEVER reach %s as GitHub, got %q (err %v)", host, tok, err)
		}
	}
	for _, host := range []string{"github.com", "gitea.com", "evil.example.com"} {
		if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Host: host, Owner: "g", Repo: "p"}); err != nil || tok != "" {
			t.Errorf("gitlab.com credential must NEVER reach %s as GitLab, got %q (err %v)", host, tok, err)
		}
	}
	// The Gitea kind must not surface the GitHub/GitLab stored entries:
	// s.forge's own credential chain answers, never the fallback.
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitea, forge.RepoRef{Host: "gitea.com", Owner: "o", Repo: "r"}); err != nil || tok != "gitea-secret" {
		t.Errorf("gitea kind = %q (err %v), want s.forge's own credential gitea-secret", tok, err)
	}

	// Env tokens still take precedence over the stored keychain entries.
	t.Setenv("GITHUB_TOKEN", "ghp_env_wins")
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Host: "github.com", Owner: "o", Repo: "r"}); err != nil || tok != "ghp_env_wins" {
		t.Errorf("env token must win over stored, got %q (err %v)", tok, err)
	}
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITLAB_TOKEN", "glt_env_wins")
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Host: "gitlab.com", Owner: "g", Repo: "p"}); err != nil || tok != "glt_env_wins" {
		t.Errorf("env token must win over stored, got %q (err %v)", tok, err)
	}
	t.Setenv("GITLAB_TOKEN", "")

	// A keychain fault with nothing stored is a loud error; with nothing in
	// the store at all the answer stays ("", nil) (public-repo posture).
	srv.keychain = &fakeKeychain{getErr: errors.New("dbus-launch missing")}
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Host: "github.com", Owner: "o", Repo: "r"}); err == nil {
		t.Errorf("keychain fault must surface, got token %q", tok)
	}
	srv.keychain = &fakeKeychain{}
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Host: "github.com", Owner: "o", Repo: "r"}); err != nil || tok != "" {
		t.Errorf("empty keychain + no git store = %q (err %v), want (\"\", nil)", tok, err)
	}
}

// TestForgeWiringGitCredentialsFallback: a ~/.git-credentials entry for an
// exact host resolves through `git credential fill` (temp HOME + a temp
// credential store — the developer's real ~/.git-credentials is never read)
// for the matching kind only, and an env token still wins over the store.
func TestForgeWiringGitCredentialsFallback(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "gitconfig"))
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	credFile := filepath.Join(home, ".git-credentials")
	if err := os.WriteFile(credFile, []byte(
		"https://token:ghp_fromgitstore@github.com\nhttps://token:glt_fromgitstore@gitlab.com\n",
	), 0o600); err != nil {
		t.Fatalf("write git-credentials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "gitconfig"), []byte(
		"[credential]\n\thelper = store --file="+credFile+"\n",
	), 0o600); err != nil {
		t.Fatalf("write gitconfig: %v", err)
	}

	srv := newForgeTestServer(t, "")
	srv.keychain = nil
	srv.forge = nil
	t.Setenv("HIRDFORGE_WORKBENCH_GITHUB_TOKEN", "")
	t.Setenv("HIRDFORGE_WORKBENCH_GITLAB_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITLAB_TOKEN", "")

	if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Host: "github.com", Owner: "o", Repo: "r"}); err != nil || tok != "ghp_fromgitstore" {
		t.Errorf("github.com git-store token = %q (err %v), want ghp_fromgitstore", tok, err)
	}
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Host: "gitlab.com", Owner: "g", Repo: "p"}); err != nil || tok != "glt_fromgitstore" {
		t.Errorf("gitlab.com git-store token = %q (err %v), want glt_fromgitstore", tok, err)
	}
	for _, host := range []string{"gitlab.com", "gitea.com", "evil.example.com"} {
		if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Host: host, Owner: "o", Repo: "r"}); err != nil || tok != "" {
			t.Errorf("github.com git credential must NEVER reach %s, got %q (err %v)", host, tok, err)
		}
	}
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Host: "github.com", Owner: "o", Repo: "r"}); err != nil || tok != "" {
		t.Errorf("gitlab.com git credential must NEVER reach github.com, got %q (err %v)", tok, err)
	}

	// Env token beats the git credential store.
	t.Setenv("GITHUB_TOKEN", "ghp_env_over_store")
	if tok, err := srv.forgeKindToken(ctx, forge.KindGitHub, forge.RepoRef{Host: "github.com", Owner: "o", Repo: "r"}); err != nil || tok != "ghp_env_over_store" {
		t.Errorf("env token must win over git store, got %q (err %v)", tok, err)
	}
}

// TestForgeWiringReviewRefSelection: the review fetch ref is forge-specific —
// refs/pull/<N>/head for GitHub and Gitea/Forgejo origins,
// refs/merge-requests/<N>/head for GitLab origins (from origin's remote URL).
func TestForgeWiringReviewRefSelection(t *testing.T) {
	cases := []struct {
		name   string
		remote string
		want   string
	}{
		{"github-https", "https://github.com/o/r.git", "refs/pull/7/head"},
		{"github-ssh", "git@github.com:o/r.git", "refs/pull/7/head"},
		{"gitea", "https://gitea.com/o/r.git", "refs/pull/7/head"},
		{"forgejo", "https://forgejo.org/o/r.git", "refs/pull/7/head"},
		{"gitlab-https", "https://gitlab.com/group/proj.git", "refs/merge-requests/7/head"},
		{"gitlab-ssh", "git@gitlab.com:group/proj.git", "refs/merge-requests/7/head"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newCommittedRepo(t)
			gitRun(t, repo, "remote", "add", "origin", tc.remote)
			srv, err := NewServer(Config{Addr: "127.0.0.1:0", DataDir: t.TempDir(), Models: []string{"m"}, DefaultModel: "m"})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			if got := srv.reviewFetchRef(context.Background(), repo, 7); got != tc.want {
				t.Errorf("reviewFetchRef(%s) = %q, want %q", tc.remote, got, tc.want)
			}
		})
	}

	// No origin remote: "" (the caller falls back to refs/pull convention).
	repo := newCommittedRepo(t)
	srv, err := NewServer(Config{Addr: "127.0.0.1:0", DataDir: t.TempDir(), Models: []string{"m"}, DefaultModel: "m"})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if got := srv.reviewFetchRef(context.Background(), repo, 7); got != "" {
		t.Errorf("reviewFetchRef without origin = %q, want \"\"", got)
	}
}

// TestForgeWiringLegacyGiteaUnrouted: unknown/self-hosted Gitea hosts stay on
// the legacy s.forge path (routeForge reports routed=false), keeping the
// existing Gitea behavior 100% intact.
func TestForgeWiringLegacyGiteaUnrouted(t *testing.T) {
	srv := newForgeTestServer(t, "")
	srv.forge = &fakeForge{cred: true}

	for _, u := range []string{"https://git.internal.example.com/o/r", "https://git.internal.example.com:3000/o/r"} {
		if _, _, ok := srv.routeForge(context.Background(), u); ok {
			t.Errorf("%s must stay on the legacy Gitea path, not pkg/forge", u)
		}
	}
	// A github.com URL routes even without a credential (public repo),
	// including on headless Linux / CI containers where the OS credential
	// store is unavailable — it must never fall back to the legacy Gitea path.
	srv.keychain = &fakeKeychain{getErr: errors.New("dbus-launch missing")}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "gitconfig"))
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("HIRDFORGE_WORKBENCH_GITHUB_TOKEN", "")
	if _, ref, ok := srv.routeForge(context.Background(), "https://github.com/o/r"); !ok || ref.Kind != forge.KindGitHub {
		t.Errorf("github.com must route through pkg/forge even when store is unavailable (ok=%v kind=%v)", ok, ref.Kind)
	}
}

// mustForgeProvider builds the routed provider for repoURL (test seam armed).
func mustForgeProvider(t *testing.T, srv *Server, repoURL string) forge.ForgeProvider {
	t.Helper()
	prov, _, ok := srv.routeForge(context.Background(), repoURL)
	if !ok {
		t.Fatalf("routeForge(%s) did not route", repoURL)
	}
	return prov
}

// forgeTestBaseHTTPClient builds a client that talks to the httptest server's
// TLS listener (httptest.NewTLSServer) or plain listener, trusting its CA.
func (s *Server) forgeTestBaseHTTPClient(base string) *http.Client {
	if !strings.HasPrefix(base, "https://") {
		return &http.Client{}
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil
	}
	conn, err := tls.Dial("tcp", u.Host, &tls.Config{InsecureSkipVerify: true}) // httptest cert
	if err != nil {
		return nil
	}
	defer conn.Close()
	if len(conn.ConnectionState().PeerCertificates) == 0 {
		return nil
	}
	pool := x509.NewCertPool()
	pool.AddCert(conn.ConnectionState().PeerCertificates[0])
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
}
