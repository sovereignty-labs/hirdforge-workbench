package forge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// --- URL parsing ------------------------------------------------------------

func TestParseRepoURLHTTPS(t *testing.T) {
	ref, err := ParseRepoURL("https://github.com/owner/repo.git")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ref.Host != "github.com" || ref.Owner != "owner" || ref.Repo != "repo" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
	if got := ref.CanonicalURL(); got != "https://github.com/owner/repo" {
		t.Fatalf("canonical URL = %q", got)
	}
}

func TestParseRepoURLSubgroups(t *testing.T) {
	ref, err := ParseRepoURL("https://gitlab.com/group/subgroup/repo")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ref.Host != "gitlab.com" || ref.Owner != "group/subgroup" || ref.Repo != "repo" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
}

func TestParseRepoURLCustomPort(t *testing.T) {
	ref, err := ParseRepoURL("https://git.example.com:8443/kit/workbench.git")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ref.Host != "git.example.com:8443" {
		t.Fatalf("host = %q", ref.Host)
	}
	if ref.Owner != "kit" || ref.Repo != "workbench" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
}

func TestParseRepoURLLocalHTTP(t *testing.T) {
	ref, err := ParseRepoURL("http://localhost:3000/owner/repo")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ref.Scheme != "http" || ref.Host != "localhost:3000" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
}

func TestParseRepoURLSCPStyleSSH(t *testing.T) {
	ref, err := ParseRepoURL("git@github.com:owner/repo.git")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ref.Host != "github.com" || ref.Owner != "owner" || ref.Repo != "repo" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
}

func TestParseRepoURLSSHScheme(t *testing.T) {
	ref, err := ParseRepoURL("ssh://git@git.example.com:2222/kit/workbench.git")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ref.Host != "git.example.com:2222" || ref.Owner != "kit" || ref.Repo != "workbench" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
}

func TestParseRepoURLDropsEmbeddedPassword(t *testing.T) {
	ref, err := ParseRepoURL("https://user:secret@github.com/owner/repo.git")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ref.Host != "github.com" || ref.Owner != "owner" || ref.Repo != "repo" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
	if strings.Contains(ref.CanonicalURL(), "secret") {
		t.Fatalf("canonical URL leaks credential: %q", ref.CanonicalURL())
	}
}

func TestParseRepoURLErrors(t *testing.T) {
	for _, bad := range []string{"", "   ", "ftp://host/owner/repo", "https://github.com", "notaurl"} {
		if _, err := ParseRepoURL(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

func TestDetectKind(t *testing.T) {
	cases := map[string]Kind{
		"https://github.com/owner/repo.git":              KindGitHub,
		"git@github.com:owner/repo.git":                  KindGitHub,
		"https://gitea.com/owner/repo":                   KindGitea,
		"https://forgejo.org/owner/repo":                 KindGitea,
		"https://gitlab.com/group/sub/repo":              KindGitLab,
		"ssh://git@gitlab.example.com:22/owner/repo.git": KindGitea, // self-hosted: unknown host, workbench default
		// Unknown hosts fall back to the workbench default (Gitea).
		"https://git.internal.example.com/kit/workbench.git": KindGitea,
	}
	for url, want := range cases {
		if got := DetectKind(url); got != want {
			t.Errorf("DetectKind(%q) = %q, want %q", url, got, want)
		}
	}
}

// --- ReviewRef ---------------------------------------------------------------

func TestReviewRef(t *testing.T) {
	gh, _ := New(Config{Kind: KindGitHub})
	gt, _ := New(Config{Kind: KindGitea})
	gl, _ := New(Config{Kind: KindGitLab})
	if got := gh.ReviewRef(7); got != "refs/pull/7/head" {
		t.Errorf("github review ref = %q", got)
	}
	if got := gt.ReviewRef(42); got != "refs/pull/42/head" {
		t.Errorf("gitea review ref = %q", got)
	}
	if got := gl.ReviewRef(42); got != "refs/merge-requests/42/head" {
		t.Errorf("gitlab review ref = %q", got)
	}
	if _, err := ReviewRef(KindGitLab, 0); err == nil {
		t.Error("expected error for zero number")
	}
	if _, err := ReviewRef(Kind("bitbucket"), 3); err == nil {
		t.Error("expected error for unknown kind")
	}
}

// --- Test server plumbing ----------------------------------------------------

// newForgeProvider starts an httptest server and returns a provider pointed
// at it, plus a way to assert request headers.
func newForgeProvider(t *testing.T, kind Kind, handler http.HandlerFunc) (ForgeProvider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	p, err := New(Config{Kind: kind, BaseURL: srv.URL, Token: "tok123"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p, srv
}

func repoRefFor(t *testing.T, srvURL string) RepoRef {
	t.Helper()
	ref, err := ParseRepoURL(strings.Replace(srvURL, "http://", "https://", 1) + "/owner/repo.git")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// The provider talks http (httptest), so rewrite the scheme.
	ref.Scheme = "http"
	// Split host:port from the httptest URL.
	i := strings.Index(strings.TrimPrefix(srvURL, "http://"), "/")
	ref.Host = srvURL[len("http://"):]
	if i >= 0 {
		ref.Host = srvURL[len("http://") : len("http://")+i]
	}
	return ref
}

var prJSON = `{"number":5,"html_url":"http://forge/owner/repo/pulls/5","title":"t","state":"open","draft":false,"merged":false,"mergeable":true,"created_at":"2026-01-01T00:00:00Z","user":{"login":"alice"},"head":{"ref":"feat","sha":"abc123"},"base":{"ref":"main"}}`

func TestGitHubCreateAndGetPullRequest(t *testing.T) {
	var gotAuth, gotAccept, gotVersion string
	p, srv := newForgeProvider(t, KindGitHub, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotVersion = r.Header.Get("X-GitHub-Api-Version")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/pulls":
			var body map[string]string
			jsonErr := json.NewDecoder(r.Body).Decode(&body)
			if jsonErr != nil {
				t.Fatalf("decode: %v", jsonErr)
			}
			if body["head"] != "feat" || body["base"] != "main" || body["title"] != "t" {
				t.Fatalf("unexpected payload: %v", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(prJSON))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/pulls/5":
			_, _ = w.Write([]byte(prJSON))
		default:
			http.NotFound(w, r)
		}
	})
	repo := repoRefFor(t, srv.URL)
	ctx := context.Background()

	pr, err := p.CreatePullRequest(ctx, repo, CreatePRRequest{Title: "t", Head: "feat", Base: "main"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if pr.Number != 5 || pr.HeadSHA != "abc123" || pr.Mergeable == nil || !*pr.Mergeable {
		t.Fatalf("unexpected PR: %+v", pr)
	}
	if gotAuth != "Bearer tok123" {
		t.Errorf("Authorization = %q, want Bearer tok123", gotAuth)
	}
	if gotAccept != "application/vnd.github+json" || gotVersion != "2022-11-28" {
		t.Errorf("headers: Accept=%q version=%q", gotAccept, gotVersion)
	}

	got, err := p.GetPullRequest(ctx, repo, 5)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Number != 5 {
		t.Fatalf("unexpected PR: %+v", got)
	}
	if _, err := p.GetPullRequest(ctx, repo, -1); err == nil {
		t.Error("expected error for invalid number")
	}
}

func TestGitHubCreatePullAlreadyExists(t *testing.T) {
	p, srv := newForgeProvider(t, KindGitHub, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/pulls":
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"Validation Failed","errors":[{"message":"A pull request already exists for owner:feat."}]}`))
				return
			}
			// GET: the open-PR lookup.
			_, _ = w.Write([]byte(`[{"number":9,"html_url":"http://forge/owner/repo/pull/9","title":"dup","state":"open","user":{"login":"bob"},"head":{"ref":"feat","sha":"s"},"base":{"ref":"main"}}]`))
		default:
			http.NotFound(w, r)
		}
	})
	repo := repoRefFor(t, srv.URL)
	pr, err := p.CreatePullRequest(context.Background(), repo, CreatePRRequest{Title: "t", Head: "feat", Base: "main"})
	if !IsPullExists(err) {
		t.Fatalf("expected PullExistsError, got %v", err)
	}
	if pr == nil || pr.Number != 9 {
		t.Fatalf("expected the existing PR #9, got %+v", pr)
	}
}

func TestGitHubChecksAggregation(t *testing.T) {
	p, srv := newForgeProvider(t, KindGitHub, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/status/abc123":
			_, _ = w.Write([]byte(`{"state":"pending","statuses":[{"context":"ci/lint","state":"success"},{"context":"ci/build","state":"pending"}]}`))
		case "/repos/owner/repo/check-runs/abc123":
			_, _ = w.Write([]byte(`{"check_runs":[{"name":"tests","status":"completed","conclusion":"failure","output":{"title":"tests failed"}},{"name":"deploy","status":"in_progress"}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	repo := repoRefFor(t, srv.URL)
	ci, err := p.ListPullRequestChecks(context.Background(), repo, "abc123")
	if err != nil {
		t.Fatalf("checks: %v", err)
	}
	if ci.State != CIFailure {
		t.Errorf("state = %q, want failure (a failed check wins over pending)", ci.State)
	}
	if len(ci.Checks) != 4 {
		t.Fatalf("expected 4 checks, got %d", len(ci.Checks))
	}
}

func TestGitHubChecksPendingOnly(t *testing.T) {
	p, srv := newForgeProvider(t, KindGitHub, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/status/abc123":
			http.NotFound(w, r) // no combined status recorded
		case "/repos/owner/repo/check-runs/abc123":
			_, _ = w.Write([]byte(`{"check_runs":[{"name":"tests","status":"queued","conclusion":null}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	repo := repoRefFor(t, srv.URL)
	ci, err := p.ListPullRequestChecks(context.Background(), repo, "abc123")
	if err != nil {
		t.Fatalf("checks: %v", err)
	}
	if ci.State != CIPending || len(ci.Checks) != 1 {
		t.Fatalf("expected pending with 1 check, got %+v", ci)
	}
}

func TestGitHubMergeValidation(t *testing.T) {
	p, srv := newForgeProvider(t, KindGitHub, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/repos/owner/repo/pulls/5/merge" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["merge_method"] != "squash" || body["delete_branch"] != true {
				t.Fatalf("unexpected merge payload: %v", body)
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	})
	repo := repoRefFor(t, srv.URL)
	if err := p.MergePullRequest(context.Background(), repo, 5, MergeOptions{Method: "squash", DeleteBranch: true}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if err := p.MergePullRequest(context.Background(), repo, 5, MergeOptions{Method: "bogus"}); err == nil {
		t.Error("expected error for invalid merge method")
	}
}

// --- Error classification (all providers share checkAPIStatus) --------------

func TestAPIErrorClassification(t *testing.T) {
	cases := []struct {
		status int
		class  ErrorClass
	}{
		{http.StatusUnauthorized, ErrUnauthorized},
		{http.StatusForbidden, ErrForbidden},
		{http.StatusNotFound, ErrNotFound},
		{http.StatusMethodNotAllowed, ErrNone},
		{http.StatusUnprocessableEntity, ErrUnprocessable},
		{http.StatusTooManyRequests, ErrRateLimited},
		{http.StatusInternalServerError, ErrServer},
	}
	for _, c := range cases {
		err := checkAPIStatus(KindGitHub, "op", c.status, []byte("body"), "tok123")
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("status %d: not an APIError", c.status)
		}
		if apiErr.Status != c.status || apiErr.Class != c.class {
			t.Errorf("status %d: class = %v, want %v", c.status, apiErr.Class, c.class)
		}
		if strings.Contains(apiErr.Error(), "tok123") {
			t.Errorf("status %d: error leaks token", c.status)
		}
	}
	if err := checkAPIStatus(KindGitHub, "op", http.StatusOK, nil, ""); err != nil {
		t.Errorf("200 should not error: %v", err)
	}
}

func TestProviderErrorStatuses(t *testing.T) {
	// 401 / 403 / 404 / 405 / 422 through a real provider call.
	statuses := []struct {
		code  int
		class ErrorClass
	}{
		{http.StatusUnauthorized, ErrUnauthorized},
		{http.StatusForbidden, ErrForbidden},
		{http.StatusNotFound, ErrNotFound},
		{http.StatusMethodNotAllowed, ErrNone},
		{http.StatusUnprocessableEntity, ErrUnprocessable},
	}
	for _, tc := range statuses {
		p, srv := newForgeProvider(t, KindGitea, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.code)
			_, _ = w.Write([]byte(`{"message":"nope"}`))
		})
		repo := repoRefFor(t, srv.URL)
		_, err := p.GetPullRequest(context.Background(), repo, 1)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != tc.code || apiErr.Class != tc.class {
			t.Errorf("status %d: got %v", tc.code, err)
		}
	}
}

// --- Gitea --------------------------------------------------------------------

func TestGiteaSnapshotSemantics(t *testing.T) {
	var gotAuth string
	p, srv := newForgeProvider(t, KindGitea, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/api/v1/repos/owner/repo/pulls/5":
			_, _ = w.Write([]byte(`{"number":5,"html_url":"http://forge/owner/repo/pulls/5","title":"t","state":"open","merged":false,"draft":false,"mergeable":true,"comments":2,"user":{"login":"alice"},"head":{"ref":"feat","sha":"abc123"},"base":{"ref":"main"}}`))
		case "/api/v1/repos/owner/repo/commits/abc123/status":
			_, _ = w.Write([]byte(`{"state":"success","total_count":1,"statuses":[{"context":"ci","status":"success","description":"ok","target_url":"http://ci/1"}]}`))
		case "/api/v1/repos/owner/repo/issues/5/comments":
			_, _ = w.Write([]byte(`[{"id":11,"body":"hi","created_at":"2026-01-01T00:00:00Z","user":{"login":"bob"}}]`))
		case "/api/v1/repos/owner/repo/pulls/5/reviews":
			_, _ = w.Write([]byte(`[{"id":21,"body":"lgtm","state":"APPROVED","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"carol"}},{"id":22,"body":"draft","state":"PENDING","user":{"login":"carol"}}]`))
		case "/api/v1/repos/owner/repo/pulls/5/merge":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})
	repo := repoRefFor(t, srv.URL)
	ctx := context.Background()

	pr, err := p.GetPullRequest(ctx, repo, 5)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if pr.Number != 5 || pr.HeadSHA != "abc123" {
		t.Fatalf("unexpected PR: %+v", pr)
	}
	if gotAuth != "token tok123" {
		t.Errorf("Authorization = %q, want token tok123", gotAuth)
	}

	ci, err := p.ListPullRequestChecks(ctx, repo, "abc123")
	if err != nil {
		t.Fatalf("checks: %v", err)
	}
	if ci.State != CISuccess || len(ci.Checks) != 1 || ci.Checks[0].Source != SourceCommitStatus {
		t.Fatalf("unexpected CI: %+v", ci)
	}

	comments, err := p.ListPullRequestComments(ctx, repo, 5)
	if err != nil {
		t.Fatalf("comments: %v", err)
	}
	if len(comments) != 2 {
		t.Fatalf("expected 2 comments (issue + APPROVED review, PENDING skipped), got %d", len(comments))
	}
	if comments[0].Kind != CommentIssue || comments[1].Kind != CommentReview || comments[1].State != "APPROVED" {
		t.Fatalf("unexpected comments: %+v", comments)
	}

	if err := p.MergePullRequest(ctx, repo, 5, MergeOptions{Method: "rebase"}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if err := p.MergePullRequest(ctx, repo, 5, MergeOptions{Method: "invalid"}); err == nil {
		t.Error("expected error for invalid merge method")
	}
}

func TestGiteaCreateConflict(t *testing.T) {
	p, srv := newForgeProvider(t, KindGitea, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/owner/repo/pulls":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"A pull request for this branch already exists","url":"http://forge/owner/repo/pulls/3"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/owner/repo/pulls":
			_, _ = w.Write([]byte(`[{"number":3,"html_url":"http://forge/owner/repo/pulls/3","title":"dup","state":"open","user":{"login":"bob"},"head":{"ref":"feat","sha":"s"},"base":{"ref":"main"}}]`))
		default:
			http.NotFound(w, r)
		}
	})
	repo := repoRefFor(t, srv.URL)
	pr, err := p.CreatePullRequest(context.Background(), repo, CreatePRRequest{Title: "t", Head: "feat", Base: "main"})
	if !IsPullExists(err) {
		t.Fatalf("expected PullExistsError, got %v", err)
	}
	if pr == nil || pr.Number != 3 {
		t.Fatalf("expected existing PR #3, got %+v", pr)
	}
}

// --- GitLab ------------------------------------------------------------------

func TestGitlabMergeRequestFlow(t *testing.T) {
	var gotToken, gotPath string
	p, srv := newForgeProvider(t, KindGitLab, func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("PRIVATE-TOKEN")
		gotPath = r.URL.EscapedPath()
		switch gotPath {
		case "/api/v4/projects/owner%2Frepo/merge_requests/7":
			_, _ = w.Write([]byte(`{"id":101,"iid":7,"web_url":"http://forge/owner/repo/-/merge_requests/7","title":"mr","state":"opened","draft":false,"work_in_progress":false,"merge_status":"can_be_merged","source_branch":"feat","target_branch":"main","sha":"def456","created_at":"2026-01-01T00:00:00Z","author":{"username":"alice"}}`))
		case "/api/v4/projects/owner%2Frepo/merge_requests/7/merge":
			if r.Method != http.MethodPut {
				http.Error(w, "method", http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"state":"merged","merge_commit_sha":"x"}`))
		default:
			http.NotFound(w, r)
		}
	})
	repo := repoRefFor(t, srv.URL)
	ctx := context.Background()

	pr, err := p.GetPullRequest(ctx, repo, 7)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if gotToken != "tok123" {
		t.Errorf("PRIVATE-TOKEN = %q", gotToken)
	}
	if gotPath != "/api/v4/projects/owner%2Frepo/merge_requests/7" {
		t.Errorf("path = %q (project path must be URL-encoded)", gotPath)
	}
	if pr.Number != 7 || pr.State != "open" || pr.HeadSHA != "def456" {
		t.Fatalf("unexpected MR: %+v", pr)
	}
	if pr.Mergeable == nil || !*pr.Mergeable {
		t.Fatalf("expected mergeable, got %+v", pr.Mergeable)
	}

	if err := p.MergePullRequest(ctx, repo, 7, MergeOptions{Method: "merge"}); err != nil {
		t.Fatalf("merge: %v", err)
	}
}

func TestGitlabChecksAggregation(t *testing.T) {
	p, srv := newForgeProvider(t, KindGitLab, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/owner%2Frepo/pipelines":
			_, _ = w.Write([]byte(`[{"id":99,"status":"running","ref":"feat"}]`))
		case "/api/v4/projects/owner%2Frepo/pipelines/99/jobs":
			_, _ = w.Write([]byte(`[{"id":1,"name":"build","status":"success"},{"id":2,"name":"test","status":"running"}]`))
		default:
			http.NotFound(w, r)
		}
	})
	repo := repoRefFor(t, srv.URL)
	ci, err := p.ListPullRequestChecks(context.Background(), repo, "def456def456")
	if err != nil {
		t.Fatalf("checks: %v", err)
	}
	if ci.State != CIPending {
		t.Errorf("state = %q, want pending (success + running)", ci.State)
	}
	if len(ci.Checks) != 3 {
		t.Fatalf("expected 3 checks (pipeline + 2 jobs), got %d", len(ci.Checks))
	}
}

func TestGitlabChecksNoPipelines(t *testing.T) {
	p, srv := newForgeProvider(t, KindGitLab, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	repo := repoRefFor(t, srv.URL)
	ci, err := p.ListPullRequestChecks(context.Background(), repo, "def456")
	if err != nil {
		t.Fatalf("checks: %v", err)
	}
	if ci.State != CINone || len(ci.Checks) != 0 {
		t.Fatalf("expected empty CI, got %+v", ci)
	}
}

// --- Factory -------------------------------------------------------------------

func TestNewRejectsUnknownKind(t *testing.T) {
	if _, err := New(Config{Kind: Kind("bitbucket")}); err == nil {
		t.Fatal("expected error for unknown kind")
	}
}

func TestNewDerivesBaseFromRepoURL(t *testing.T) {
	p, err := New(Config{Kind: KindGitHub, RepoURL: "https://github.com/owner/repo.git"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.Kind() != KindGitHub {
		t.Fatalf("kind = %q", p.Kind())
	}
}

func TestTokenNeverLeaks(t *testing.T) {
	p, srv := newForgeProvider(t, KindGitea, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		// Echo the token in the body: the error builder must redact it.
		_, _ = w.Write([]byte(`{"message":"bad token tok123"}`))
	})
	repo := repoRefFor(t, srv.URL)
	_, err := p.GetPullRequest(context.Background(), repo, 1)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "tok123") {
		t.Fatalf("error leaks token: %v", err)
	}
}

func TestCombineCI(t *testing.T) {
	if got := combineCI(nil); got != CINone {
		t.Errorf("empty = %q", got)
	}
	if got := combineCI([]Check{{Status: "success"}}); got != CISuccess {
		t.Errorf("success = %q", got)
	}
	if got := combineCI([]Check{{Status: "success"}, {Status: "pending"}}); got != CIPending {
		t.Errorf("pending wins = %q", got)
	}
	if got := combineCI([]Check{{Status: "pending"}, {Status: "failure"}}); got != CIFailure {
		t.Errorf("failure wins = %q", got)
	}
	if got := combineCI([]Check{{Status: "success"}, {Status: "weird"}}); got != CIUnknown {
		t.Errorf("unknown = %q", got)
	}
}

// --- Review catch regressions ------------------------------------------------

// Catch 1: a malformed URL carrying user:pass@ userinfo must NEVER leak the
// password in the returned error.
func TestCredentialEchoOnMalformedURLs(t *testing.T) {
	cases := []struct {
		name string
		url  string
	}{
		{"ssh no path", "ssh://user:pass@host"},
		{"https no path", "https://user:pass@host"},
		{"ssh userinfo only", "ssh://user:pass@"},
		{"http no path", "http://user:pass@host"},
		{"unsupported scheme", "ftp://user:pass@host/owner/repo"},
		{"unsafe path segment", "https://host/owner/../etc"},
		{"single segment path", "https://host/owneronly"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRepoURL(tc.url)
			if err == nil {
				t.Fatalf("expected error for %q", tc.url)
			}
			if strings.Contains(err.Error(), "pass") {
				t.Fatalf("error leaks password for %q: %v", tc.url, err)
			}
		})
	}
}

// Catch 2: owner and repo segments are escaped independently on the GitHub and
// Gitea URL builders; segments that would inject path/query parts are rejected.
func TestGitHubGiteaPathSegmentEscaping(t *testing.T) {
	// Injection attempts must be rejected outright.
	for _, bad := range []RepoRef{
		{Owner: "a/b", Repo: "r"},
		{Owner: "o", Repo: "r?x=1"},
		{Owner: "o", Repo: "r#frag"},
		{Owner: "", Repo: "r"},
		{Owner: "o", Repo: ""},
		{Owner: "%2e%2e", Repo: "r"},
	} {
		for _, kind := range []Kind{KindGitHub, KindGitea} {
			p, _ := New(Config{Kind: kind, BaseURL: "https://forge.example.com"})
			_, err := p.GetPullRequest(context.Background(), bad, 1)
			if err == nil {
				t.Fatalf("%s: expected rejection for segment %+v", kind, bad)
			}
		}
	}

	// A segment needing escaping (a space) is escaped, not rejected, and the
	// request reaches the server with the escaped path.
	var gotPath string
	p, srv := newForgeProvider(t, KindGitea, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		w.WriteHeader(http.StatusNotFound)
	})
	repo := repoRefFor(t, srv.URL)
	repo.Owner = "my org"
	_, _ = p.GetPullRequest(context.Background(), repo, 1)
	if !strings.Contains(gotPath, "my%20org") {
		t.Fatalf("owner segment not escaped: %q", gotPath)
	}
}

// Catch 3: GitHub merge normalizes an empty method to "merge" (never sends
// merge_method: "", which GitHub answers 422); GitLab rejects rebase.
func TestGitHubEmptyMergeMethodDefaultsToMerge(t *testing.T) {
	var body map[string]string
	p, srv := newForgeProvider(t, KindGitHub, func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusOK)
	})
	repo := repoRefFor(t, srv.URL)
	if err := p.MergePullRequest(context.Background(), repo, 5, MergeOptions{}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if body["merge_method"] != "merge" {
		t.Fatalf("merge_method = %q, want merge", body["merge_method"])
	}
}

func TestGitlabMergeRejectsRebase(t *testing.T) {
	p, srv := newForgeProvider(t, KindGitLab, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("server should not be called for rebase merge")
		w.WriteHeader(http.StatusOK)
	})
	repo := repoRefFor(t, srv.URL)
	err := p.MergePullRequest(context.Background(), repo, 1, MergeOptions{Method: "rebase"})
	if err == nil {
		t.Fatal("expected rebase rejection")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "rebase") {
		t.Fatalf("error should name rebase: %v", err)
	}
}

// Catch 4: a cancelled check run maps to failure, matching combineCI, so it
// never stays stuck as pending.
func TestCancelledCheckRunMapsToFailure(t *testing.T) {
	if got := mapGitHubCheckRun("completed", "cancelled"); got != "failure" {
		t.Fatalf("mapGitHubCheckRun(cancelled) = %q, want failure", got)
	}
	// End-to-end: a cancelled check must not drag combined state to pending.
	p, srv := newForgeProvider(t, KindGitHub, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/status/"):
			w.Write([]byte(`{"state":"pending","statuses":[]}`))
		case strings.Contains(r.URL.Path, "/check-runs/"):
			w.Write([]byte(`{"check_runs":[{"name":"ci","status":"completed","conclusion":"cancelled"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	repo := repoRefFor(t, srv.URL)
	ci, err := p.ListPullRequestChecks(context.Background(), repo, "abc123")
	if err != nil {
		t.Fatalf("checks: %v", err)
	}
	if ci.State != CIFailure {
		t.Fatalf("combined state = %q, want failure", ci.State)
	}
	for _, c := range ci.Checks {
		if c.Status == CIPending && c.Context == "ci" {
			t.Fatalf("cancelled check left pending: %+v", c)
		}
	}
}
