package scms

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParsePullURL(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		wantURL   string
		wantNum   int
		wantError bool
	}{
		{
			name:    "gitea pulls URL",
			raw:     "https://git.example.com/acme/workbench/pulls/18",
			wantURL: "https://git.example.com/acme/workbench",
			wantNum: 18,
		},
		{
			name:    "github pull URL with subpath and query",
			raw:     "https://GitHub.com/Kit/Demo/pull/42/files?w=1#diff",
			wantURL: "https://github.com/kit/demo",
			wantNum: 42,
		},
		{
			name:    "explicit port normalized",
			raw:     "https://forge.lan:8443/Kit/Repo/pulls/7/",
			wantURL: "https://forge.lan:8443/kit/repo",
			wantNum: 7,
		},
		{
			name:      "rejects http",
			raw:       "http://git.example.com/acme/workbench/pulls/18",
			wantError: true,
		},
		{
			name:      "rejects embedded credentials",
			raw:       "https://user:secret@git.example.com/acme/workbench/pulls/18",
			wantError: true,
		},
		{
			name:      "rejects non-numeric pull number",
			raw:       "https://git.example.com/acme/workbench/pulls/abc",
			wantError: true,
		},
		{
			name:      "rejects zero pull number",
			raw:       "https://git.example.com/acme/workbench/pulls/0",
			wantError: true,
		},
		{
			name:      "rejects bare repo URL",
			raw:       "https://git.example.com/acme/workbench",
			wantError: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			canon, num, err := ParsePullURL(tc.raw)
			if tc.wantError {
				if err == nil {
					t.Fatalf("ParsePullURL(%q) = (%v, %d, nil); want error", tc.raw, canon, num)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParsePullURL(%q) error = %v", tc.raw, err)
			}
			if canon.URL != tc.wantURL || num != tc.wantNum {
				t.Fatalf("ParsePullURL(%q) = (%q, %d); want (%q, %d)", tc.raw, canon.URL, num, tc.wantURL, tc.wantNum)
			}
		})
	}
}

func TestGiteaGetPullSnapshot(t *testing.T) {
	const secretTok = "tok-super-secret-value"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token "+secretTok {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, "bad token %s", secretTok)
			return
		}
		w.Header().Set("content-type", "application/json")
		switch r.URL.Path {
		case "/api/v1/repos/kit/demo/pulls/18":
			fmt.Fprint(w, `{
				"number": 18,
				"title": "P11 async sub-agents",
				"state": "open",
				"merged": false,
				"draft": false,
				"mergeable": true,
				"html_url": "https://git.example.com/kit/demo/pulls/18",
				"comments": 2,
				"head": {"ref": "p11/async-subagents", "sha": "1f7452e"},
				"base": {"ref": "main"}
			}`)
		case "/api/v1/repos/kit/demo/commits/1f7452e/status":
			fmt.Fprint(w, `{
				"state": "success",
				"total_count": 1,
				"statuses": [{
					"context": "ci / build-scan (pull_request)",
					"status": "success",
					"description": "Successful in 2m45s",
					"target_url": "https://git.example.com/kit/demo/actions/runs/1208"
				}]
			}`)
		case "/api/v1/repos/kit/demo/issues/18/comments":
			fmt.Fprint(w, `[
				{"id": 101, "body": "looks good", "created_at": "2026-11-21T04:00:00Z", "user": {"login": "kit"}},
				{"id": 105, "body": "one nit", "created_at": "2026-11-21T04:05:00Z", "user": {"login": "reviewer"}}
			]`)
		case "/api/v1/repos/kit/demo/pulls/18/reviews":
			fmt.Fprint(w, `[
				{"id": 201, "body": "draft note", "state": "PENDING", "updated_at": "2026-11-21T04:06:00Z", "user": {"login": "kit"}},
				{"id": 202, "body": "ship it", "state": "APPROVED", "submitted_at": "2026-11-21T04:10:00Z", "user": {"login": "kit"}}
			]`)
		case "/api/v1/repos/kit/demo/pulls/99":
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "boom echoing %s", secretTok)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	g := &Gitea{Token: secretTok, Client: srv.Client()}
	snap, err := g.GetPullSnapshot(context.Background(), srv.URL+"/kit/demo", 18)
	if err != nil {
		t.Fatalf("GetPullSnapshot() error = %v", err)
	}
	if snap.Number != 18 || snap.State != "open" || snap.Merged || snap.HeadSHA != "1f7452e" {
		t.Fatalf("unexpected PR fields: %+v", snap)
	}
	if snap.Mergeable == nil || !*snap.Mergeable {
		t.Fatalf("Mergeable = %v; want true", snap.Mergeable)
	}
	if snap.CIState != "success" || len(snap.Checks) != 1 || snap.Checks[0].Context != "ci / build-scan (pull_request)" {
		t.Fatalf("unexpected CI fields: state=%q checks=%+v", snap.CIState, snap.Checks)
	}
	if snap.MaxCommentID != 105 || snap.MaxReviewID != 202 {
		t.Fatalf("MaxCommentID=%d MaxReviewID=%d; want 105, 202 (PENDING review must be skipped)", snap.MaxCommentID, snap.MaxReviewID)
	}
	if len(snap.Comments) != 3 {
		t.Fatalf("len(Comments) = %d; want 3 (2 comments + 1 submitted review)", len(snap.Comments))
	}

	// Secret must never leak in error strings even if server echoes it back.
	_, err = g.GetPullSnapshot(context.Background(), srv.URL+"/kit/demo", 99)
	if err == nil {
		t.Fatalf("expected error on 500")
	}
	if strings.Contains(err.Error(), secretTok) {
		t.Fatalf("error leaked secret token: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected redacted marker in error: %v", err)
	}

	// 401 fails loudly.
	bad := &Gitea{Token: "wrong", Client: srv.Client()}
	if _, err := bad.GetPullSnapshot(context.Background(), srv.URL+"/kit/demo", 18); err == nil || !strings.Contains(err.Error(), "rejected (401)") {
		t.Fatalf("expected loud 401 error, got %v", err)
	}
}

func TestGiteaGetPullSnapshotComments403FallbackToAnonymous(t *testing.T) {
	// Token has repository:read/write (pulls/18 succeeds) but lacks issue:read,
	// so comments returns 403. Anonymous (no auth) GET succeeds on this public repo.
	const secretTok = "tok-repo-only"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		w.Header().Set("content-type", "application/json")
		switch r.URL.Path {
		case "/api/v1/repos/kit/demo/pulls/18":
			if auth != "token "+secretTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"number":18,"title":"fallback test","state":"open","merged":false,"mergeable":true,"html_url":"https://git.example.com/kit/demo/pulls/18","head":{"ref":"f","sha":"abc"},"base":{"ref":"main"}}`)
		case "/api/v1/repos/kit/demo/commits/abc/status":
			if auth != "token "+secretTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"state":"success","total_count":1,"statuses":[{"context":"ci","status":"success"}]}`)
		case "/api/v1/repos/kit/demo/issues/18/comments":
			if auth != "token "+secretTok {
				// Anonymous: succeeds on public repo.
				fmt.Fprint(w, `[{"id":50,"body":"public comment","created_at":"2026-11-21T05:00:00Z","user":{"login":"anon"}}]`)
				return
			}
			// Authenticated but lacks issue:read scope.
			w.WriteHeader(http.StatusForbidden)
		case "/api/v1/repos/kit/demo/pulls/18/reviews":
			if auth != "token "+secretTok {
				fmt.Fprint(w, `[]`)
				return
			}
			fmt.Fprint(w, `[]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	g := &Gitea{Token: secretTok, Client: srv.Client()}
	snap, err := g.GetPullSnapshot(context.Background(), srv.URL+"/kit/demo", 18)
	if err != nil {
		t.Fatalf("GetPullSnapshot() error = %v", err)
	}
	if len(snap.Comments) != 1 || snap.Comments[0].ID != 50 || snap.MaxCommentID != 50 {
		t.Fatalf("expected fallback anonymous comments, got %+v", snap.Comments)
	}
	if snap.State != "open" || snap.CIState != "success" {
		t.Fatalf("PR state/CI should be preserved: %+v", snap)
	}
}

func TestGiteaGetPullSnapshotComments403DegradeClean(t *testing.T) {
	// Token lacks issue:read (comments 403), anonymous also 403 (private repo).
	// Snapshot should degrade to empty comments but preserve PR state/CI.
	const secretTok = "tok-no-issue-read"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		w.Header().Set("content-type", "application/json")
		switch r.URL.Path {
		case "/api/v1/repos/kit/demo/pulls/18":
			if auth != "token "+secretTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"number":18,"title":"degrade test","state":"open","merged":false,"mergeable":true,"html_url":"https://git.example.com/kit/demo/pulls/18","head":{"ref":"f","sha":"def"},"base":{"ref":"main"}}`)
		case "/api/v1/repos/kit/demo/commits/def/status":
			if auth != "token "+secretTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"state":"pending","total_count":1,"statuses":[{"context":"ci","status":"pending"}]}`)
		case "/api/v1/repos/kit/demo/issues/18/comments":
			// Both auth and anonymous get 403 (private repo, no issue:read).
			w.WriteHeader(http.StatusForbidden)
		case "/api/v1/repos/kit/demo/pulls/18/reviews":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	g := &Gitea{Token: secretTok, Client: srv.Client()}
	snap, err := g.GetPullSnapshot(context.Background(), srv.URL+"/kit/demo", 18)
	if err != nil {
		t.Fatalf("GetPullSnapshot() error = %v (should degrade gracefully)", err)
	}
	if snap.Number != 18 || snap.State != "open" {
		t.Fatalf("PR state should be preserved: %+v", snap)
	}
	if len(snap.Comments) != 0 {
		t.Fatalf("comments should be empty when both auth and anonymous fail, got %+v", snap.Comments)
	}
	if snap.CIState != "pending" {
		t.Fatalf("CI state should be preserved: %q", snap.CIState)
	}
}
