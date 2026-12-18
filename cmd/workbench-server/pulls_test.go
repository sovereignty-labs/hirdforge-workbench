package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

// Task 9.8 — the activity pane's Open PRs list. The three states are the
// contract: a local project (or no credential) is an EXPLAINED empty, a
// listing failure is loud (502) — never rendered as "no PRs" — and the
// forge's own answer passes through unchanged.

// scmPullServer: an SCM project opened against the fake forge; the caller's
// fake carries the pulls state (cred/list/error) under test.
func scmPullServer(t *testing.T, f *fakeForge) (*httptest.Server, string) {
	t.Helper()
	srv, base := newSCMServer(t, true, nil)
	f.reachable, f.fixture = base.reachable, base.fixture
	srv.forge = f
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	code, proj, eb := doProject(t, ts, map[string]any{"repo_url": "https://git.example.com/kit/demo"})
	if code != http.StatusCreated {
		t.Fatalf("open SCM project: %d %+v", code, eb)
	}
	return ts, proj.ID
}

func getPulls(t *testing.T, ts *httptest.Server, id string) (int, pullsResponse, map[string]any) {
	t.Helper()
	var ok pullsResponse
	var bad map[string]any
	code := doJSON(t, http.MethodGet, ts.URL+"/api/v1/projects/"+id+"/pulls", nil, &ok, &bad)
	return code, ok, bad
}

func TestPullsLocalProjectIsExplainedEmpty(t *testing.T) {
	srv, _ := newSCMServer(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	_, proj, _ := doProject(t, ts, map[string]any{"path": newCommittedRepo(t)})

	code, res, _ := getPulls(t, ts, proj.ID)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if res.Available || !strings.Contains(res.Reason, "local-path") {
		t.Errorf("body = %+v, want available:false naming the local-path reason", res)
	}
	if res.Pulls == nil {
		t.Error("pulls must be [] not null")
	}
}

func TestPullsNoCredentialIsExplainedEmpty(t *testing.T) {
	f := fakeForge{} // cred false
	ts, id := scmPullServer(t, &f)
	code, res, _ := getPulls(t, ts, id)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if res.Available || !strings.Contains(res.Reason, "credential") {
		t.Errorf("body = %+v, want the missing-credential reason", res)
	}
}

func TestPullsWithCredentialLists(t *testing.T) {
	f := fakeForge{cred: true, pulls: []scmspkg.Pull{
		{Number: 7, Title: "rail", State: "open", Author: "kit",
			WebURL: "https://git.example.com/kit/demo/pulls/7", CreatedAt: "2026-09-10T00:00:00Z"},
	}}
	ts, id := scmPullServer(t, &f)
	code, res, _ := getPulls(t, ts, id)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if !res.Available || len(res.Pulls) != 1 || res.Pulls[0].Number != 7 || res.Pulls[0].Title != "rail" {
		t.Errorf("body = %+v, want the forge's single open PR", res)
		raw, _ := json.Marshal(res)
		if !strings.Contains(string(raw), `"author":"kit"`) {
			t.Errorf("wire = %s, want the author field", raw)
		}
	}
}

func TestPullsForgeFailureIsLoud(t *testing.T) {
	f := fakeForge{cred: true, err: errors.New("gitea pulls https://git.example.com/kit/demo: the configured credential was rejected (401)")}
	ts, id := scmPullServer(t, &f)
	code, _, bad := getPulls(t, ts, id)
	if code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 — a failed listing is never a silent empty", code)
	}
	msg, _ := bad["error"].(string)
	if !strings.Contains(msg, "rejected") {
		t.Errorf("body = %v, want the forge's error carried through", bad)
	}
}

func TestPullsUnknownProject404(t *testing.T) {
	f := fakeForge{}
	ts, _ := scmPullServer(t, &f)
	code, _, _ := getPulls(t, ts, "p_999")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", code)
	}
}
