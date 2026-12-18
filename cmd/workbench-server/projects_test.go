package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness/acpharness"
)

// newAPIServer builds a Server with a temp data dir and a configured model
// list (the Phase 2 model surface: HIRDFORGE_WORKBENCH_MODELS semantics via
// Config directly, so tests never touch the operator's env).
func newAPIServer(t *testing.T) *httptest.Server {
	t.Helper()
	cfg := Config{
		Addr:         "127.0.0.1:7777",
		DataDir:      t.TempDir(),
		Token:        "",
		Models:       []string{"alpha", "beta"},
		DefaultModel: "alpha",
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// newGitRepo makes a real (empty) git repo in a temp dir and returns its
// path. Ground truth for the git-detection tests is a repo git itself
// answers for.
func newGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	return dir
}

func newPlainDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		t.Fatalf("test dirs must not be git repos")
	}
	return dir
}

type apiErrorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// doJSON runs one request and decodes the single JSON response body into
// out (success) and/or outErr (4xx). The body is read exactly once.
func doJSON(t *testing.T, method, url string, body []byte, out, outErr any) int {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if len(raw) > 0 {
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatalf("decode %s %s: %v: %s", method, url, err, raw)
			}
		}
		if outErr != nil && r.StatusCode >= 400 {
			if err := json.Unmarshal(raw, outErr); err != nil {
				t.Fatalf("decode error body %s %s: %v: %s", method, url, err, raw)
			}
		}
	}
	return r.StatusCode
}

func TestCreateProjectGitRepo(t *testing.T) {
	ts := newAPIServer(t)
	body, _ := json.Marshal(map[string]any{"path": newGitRepo(t), "default_model": "beta"})
	var p Project
	code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /projects status = %d, want 201", code)
	}
	if !p.IsGitRepo {
		t.Error("a git repo must come back is_git_repo=true")
	}
	if p.DefaultModel != "beta" {
		t.Errorf("default_model = %q, want beta", p.DefaultModel)
	}
	if p.ID == "" || p.CreatedAt == "" {
		t.Error("the server must generate id and created_at")
	}
}

// TestLiveResourcesCarryNullArchivedAt pins the contract's wire format
// (WORKBENCH_SERVER_API_v1.md): archived_at is carried as null on live
// projects and threads, never omitted — a missing field decodes to
// undefined on the client, which broke the session form (Task 2.5).
func TestLiveResourcesCarryNullArchivedAt(t *testing.T) {
	ts := newAPIServer(t)
	body, _ := json.Marshal(map[string]any{"path": newCommittedRepo(t)})
	resp, err := http.Post(ts.URL+"/api/v1/projects", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /projects: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /projects status = %d, want 201", resp.StatusCode)
	}
	if !strings.Contains(string(raw), `"archived_at":null`) {
		t.Errorf("live project must carry \"archived_at\":null on the wire, got: %s", raw)
	}
	var p Project
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("decode project: %v", err)
	}

	tbody, _ := json.Marshal(map[string]any{"title": "wire"})
	var th Thread
	if code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+p.ID+"/threads", tbody, &th, nil); code != http.StatusCreated {
		t.Fatalf("POST threads status = %d, want 201", code)
	}
	gr, err := http.Get(ts.URL + "/api/v1/threads/" + th.ID)
	if err != nil {
		t.Fatalf("GET thread: %v", err)
	}
	defer gr.Body.Close()
	graw, err := io.ReadAll(gr.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if gr.StatusCode != http.StatusOK {
		t.Fatalf("GET thread status = %d, want 200", gr.StatusCode)
	}
	if !strings.Contains(string(graw), `"archived_at":null`) {
		t.Errorf("live thread must carry \"archived_at\":null on the wire, got: %s", graw)
	}
}

func TestCreateProjectNonGitConfirmed(t *testing.T) {
	ts := newAPIServer(t)
	dir := newPlainDir(t)
	body, _ := json.Marshal(map[string]any{"path": dir, "git_init_confirmed": true})
	var p Project
	code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /projects status = %d, want 201", code)
	}
	if !p.IsGitRepo {
		t.Error("a confirmed git init must yield is_git_repo=true")
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		t.Errorf("git_init_confirmed must run a real git init (no .git): %v", err)
	}
}

func TestCreateProjectNonGitDeclined(t *testing.T) {
	ts := newAPIServer(t)
	dir := newPlainDir(t)
	body, _ := json.Marshal(map[string]any{"path": dir, "git_init_declined": true})
	var p Project
	code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /projects status = %d, want 201", code)
	}
	if p.IsGitRepo {
		t.Error("a declined project must be is_git_repo=false")
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
		t.Errorf("git_init_declined must not write anything (stat .git: %v)", err)
	}
}

func TestCreateProjectNonGitNeitherFlag(t *testing.T) {
	ts := newAPIServer(t)
	body, _ := json.Marshal(map[string]any{"path": newPlainDir(t)})
	var p Project
	var e apiErrorBody
	code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, &e)
	if code != http.StatusConflict {
		t.Fatalf("POST /projects status = %d, want 409", code)
	}
	if e.Code != "conflict" {
		t.Errorf("code = %q, want conflict", e.Code)
	}
	if !strings.Contains(e.Error, "git_init_confirmed") || !strings.Contains(e.Error, "git_init_declined") {
		t.Errorf("the 409 must name both choices, got %q", e.Error)
	}
}

func TestCreateProjectNonGitBothFlags(t *testing.T) {
	ts := newAPIServer(t)
	body, _ := json.Marshal(map[string]any{"path": newPlainDir(t), "git_init_confirmed": true, "git_init_declined": true})
	var p Project
	var e apiErrorBody
	code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, &e)
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}
	if e.Code != "invalid" {
		t.Errorf("code = %q, want invalid", e.Code)
	}
}

func TestCreateProjectGitFlagOnGitRepo(t *testing.T) {
	ts := newAPIServer(t)
	body, _ := json.Marshal(map[string]any{"path": newGitRepo(t), "git_init_declined": true})
	var p Project
	var e apiErrorBody
	code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, &e)
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}
	if e.Code != "invalid" {
		t.Errorf("code = %q, want invalid", e.Code)
	}
}

func TestCreateProjectPathErrors(t *testing.T) {
	ts := newAPIServer(t)

	cases := []struct {
		name string
		body map[string]any
		want int
		code string
	}{
		{"relative path", map[string]any{"path": "relative/dir"}, http.StatusBadRequest, "invalid"},
		{"nonexistent path", map[string]any{"path": "/definitely/not/here/" + t.Name()}, http.StatusNotFound, "not_found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(tc.body)
			var p Project
			var e apiErrorBody
			code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, &e)
			if code != tc.want {
				t.Fatalf("status = %d, want %d (error %q)", code, tc.want, e.Error)
			}
			if e.Code != tc.code {
				t.Errorf("code = %q, want %q", e.Code, tc.code)
			}
		})
	}

	// a file, not a directory
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"path": f})
	var p Project
	var e apiErrorBody
	if code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, &e); code != http.StatusBadRequest {
		t.Fatalf("file path: status = %d, want 400 (error %q)", code, e.Error)
	}
}

func TestCreateProjectUnknownModel(t *testing.T) {
	ts := newAPIServer(t)
	body, _ := json.Marshal(map[string]any{"path": newGitRepo(t), "default_model": "gamma"})
	var p Project
	var e apiErrorBody
	code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, &e)
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}
	if e.Code != "invalid" {
		t.Errorf("code = %q, want invalid", e.Code)
	}
	if !strings.Contains(e.Error, "alpha") || !strings.Contains(e.Error, "beta") {
		t.Errorf("the 400 must name the allowed list, got %q", e.Error)
	}
}

func TestCreateProjectDuplicatePath(t *testing.T) {
	ts := newAPIServer(t)
	dir := newGitRepo(t)
	body, _ := json.Marshal(map[string]any{"path": dir})
	var p Project
	if code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, nil); code != http.StatusCreated {
		t.Fatalf("first open: status = %d, want 201", code)
	}
	var p2 Project
	var e apiErrorBody
	if code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p2, &e); code != http.StatusConflict {
		t.Fatalf("second open: status = %d, want 409 (error %q)", code, e.Error)
	}
	if e.Code != "conflict" {
		t.Errorf("code = %q, want conflict", e.Code)
	}
}

func TestArchiveProject(t *testing.T) {
	ts := newAPIServer(t)
	body, _ := json.Marshal(map[string]any{"path": newGitRepo(t)})
	var p Project
	if code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, nil); code != http.StatusCreated {
		t.Fatalf("create: status = %d, want 201", code)
	}

	var archived Project
	code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+p.ID+"/archive", nil, &archived, nil)
	if code != http.StatusOK {
		t.Fatalf("archive: status = %d, want 200", code)
	}
	if archived.ArchivedAt == nil {
		t.Fatal("archived project must carry archived_at")
	}

	// archiving again is a conflict, not a silent no-op
	var e apiErrorBody
	code = doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+p.ID+"/archive", nil, &archived, &e)
	if code != http.StatusConflict {
		t.Fatalf("re-archive: status = %d, want 409", code)
	}

	// the archived path is free again: a fresh project may take it
	var p2 Project
	if code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p2, nil); code != http.StatusCreated {
		t.Fatalf("re-open archived path: status = %d, want 201", code)
	}

	// unknown id is a not_found
	var missing Project
	code = doJSON(t, http.MethodGet, ts.URL+"/api/v1/projects/p_999", nil, &missing, nil)
	if code != http.StatusNotFound {
		t.Fatalf("get unknown: status = %d, want 404", code)
	}
}

func TestListProjects(t *testing.T) {
	ts := newAPIServer(t)
	var p Project
	body, _ := json.Marshal(map[string]any{"path": newGitRepo(t)})
	if code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, nil); code != http.StatusCreated {
		t.Fatalf("create: status = %d, want 201", code)
	}

	var list []Project
	if code := doJSON(t, http.MethodGet, ts.URL+"/api/v1/projects", nil, &list, nil); code != http.StatusOK {
		t.Fatalf("list: status = %d, want 200", code)
	}
	if len(list) != 1 || list[0].ID != p.ID {
		t.Errorf("list = %+v, want the one created project", list)
	}
}

// TestReorderProjects (Phase 9, Task 9.6): the rail's drag writes sort_key.
// The reorder endpoint renumbers the live list; the list endpoint reads that
// order. A partial or duplicated order is a 400; an unknown id is a 404.
func TestReorderProjects(t *testing.T) {
	ts := newAPIServer(t)
	mk := func() Project {
		var p Project
		body, _ := json.Marshal(map[string]any{"path": newGitRepo(t)})
		if code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, nil); code != http.StatusCreated {
			t.Fatalf("create: status = %d, want 201", code)
		}
		return p
	}
	p1, p2, p3 := mk(), mk(), mk()

	list := func() []Project {
		var out []Project
		if code := doJSON(t, http.MethodGet, ts.URL+"/api/v1/projects", nil, &out, nil); code != http.StatusOK {
			t.Fatalf("list: status = %d, want 200", code)
		}
		return out
	}
	reorder := func(order []string) (int, []Project, apiErrorBody) {
		body, _ := json.Marshal(map[string]any{"order": order})
		var out []Project
		var e apiErrorBody
		// doJSON decodes the body into out unconditionally, but the error
		// body is an object, not a list — so decode by hand here.
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/projects/reorder", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer r.Body.Close()
		raw, _ := io.ReadAll(r.Body)
		if r.StatusCode == http.StatusOK {
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("decode reorder: %v: %s", err, raw)
			}
		} else {
			_ = json.Unmarshal(raw, &e)
		}
		return r.StatusCode, out, e
	}

	// Pre-reorder: creation order, all sort_key 0.
	got := list()
	if len(got) != 3 || got[0].ID != p1.ID || got[1].ID != p2.ID || got[2].ID != p3.ID {
		t.Fatalf("initial order = %+v, want creation order", got)
	}

	// Reorder to [p3, p1, p2]: the list reads that order and the keys are
	// renumbered 0,1,2.
	code, out, _ := reorder([]string{p3.ID, p1.ID, p2.ID})
	if code != http.StatusOK {
		t.Fatalf("reorder: status = %d, want 200", code)
	}
	if out[0].ID != p3.ID || out[1].ID != p1.ID || out[2].ID != p2.ID {
		t.Fatalf("reordered list = %+v, want [p3 p1 p2]", out)
	}
	if out[0].SortKey != 0 || out[1].SortKey != 1 || out[2].SortKey != 2 {
		t.Fatalf("sort_keys = %d,%d,%d, want 0,1,2", out[0].SortKey, out[1].SortKey, out[2].SortKey)
	}
	// A fresh list (not the reorder's echo) carries the order.
	got = list()
	if got[0].ID != p3.ID || got[1].ID != p1.ID || got[2].ID != p2.ID {
		t.Fatalf("list after reorder = %+v, want [p3 p1 p2]", got)
	}

	// Partial order (missing p2) is a 400, not a half-applied permutation.
	code, _, e := reorder([]string{p3.ID, p1.ID})
	if code != http.StatusBadRequest {
		t.Fatalf("partial reorder: status = %d, want 400 (%v)", code, e)
	}
	// The list is unchanged by the refused reorder.
	got = list()
	if got[0].ID != p3.ID || got[1].ID != p1.ID || got[2].ID != p2.ID {
		t.Fatalf("list after refused reorder = %+v, want [p3 p1 p2]", got)
	}

	// A duplicated id is a 400.
	code, _, _ = reorder([]string{p1.ID, p1.ID, p2.ID})
	if code != http.StatusBadRequest {
		t.Fatalf("duplicate reorder: status = %d, want 400", code)
	}

	// An unknown id is a 404.
	code, _, _ = reorder([]string{p1.ID, p2.ID, "p_999"})
	if code != http.StatusNotFound {
		t.Fatalf("unknown-id reorder: status = %d, want 404", code)
	}

	// An archived project stays on the rail. The order has to name it;
	// omitting it must not leave its old sort_key pinning it at the top.
	if code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+p2.ID+"/archive", nil, nil, nil); code != http.StatusOK {
		t.Fatalf("archive: status = %d, want 200", code)
	}
	code, _, e = reorder([]string{p3.ID, p1.ID})
	if code != http.StatusBadRequest {
		t.Fatalf("reorder omitting archived: status = %d, want 400 (%v)", code, e)
	}
	code, out, _ = reorder([]string{p2.ID, p3.ID, p1.ID})
	if code != http.StatusOK || len(out) != 3 || out[0].ID != p2.ID || out[1].ID != p3.ID || out[2].ID != p1.ID {
		t.Fatalf("reorder with archived: status = %d, list = %+v", code, out)
	}
	if out[0].ArchivedAt == nil || out[0].SortKey != 0 {
		t.Fatalf("archived head = %+v, want archived at sort_key 0", out[0])
	}
}

func newTestHandlerServer(t *testing.T) *Server {
	t.Helper()
	cfg := Config{
		Addr:         "127.0.0.1:7777",
		DataDir:      t.TempDir(),
		Token:        "",
		Models:       []string{"alpha", "beta"},
		DefaultModel: "alpha",
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	return srv
}

func serveJSON(t *testing.T, srv *Server, method, target string, body any, out any) int {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, target, err)
		}
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if out != nil && rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("decode %s %s (%d): %v: %s", method, target, rec.Code, err, rec.Body.String())
		}
	}
	return rec.Code
}

func TestStripURLCredentials(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"https://alice:s3cr3t@git.example.com/platform/infra.git", "https://git.example.com/platform/infra.git"},
		{"https://token@git.example.com/platform/kws-infra.git", "https://git.example.com/platform/kws-infra.git"},
		{"http://user:pass@localhost:3000/org/repo.git", "http://localhost:3000/org/repo.git"},
		{"ssh://user:pass@git.example.com:2222/org/repo.git", "ssh://git.example.com:2222/org/repo.git"},
		{"ssh://git@git.example.com/org/repo.git", "ssh://git@git.example.com/org/repo.git"},
		{"git@git.example.com:platform/infra.git", "git@git.example.com:platform/infra.git"},
		{"user:pass@git.example.com:platform/infra.git", "git.example.com:platform/infra.git"},
	}
	for _, tc := range cases {
		if got := stripURLCredentials(tc.in); got != tc.want {
			t.Errorf("stripURLCredentials(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestProjectGitRemoteURLAndIncludeArchivedAndPatch(t *testing.T) {
	srv := newTestHandlerServer(t)

	// Git repo with embedded credentials in origin remote.
	repoCreds := newGitRepo(t)
	if out, err := exec.Command("git", "-C", repoCreds, "remote", "add", "origin", "https://alice:s3cr3t@git.example.com/platform/kws-infra.git").CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v: %s", err, out)
	}
	// Git repo with no origin remote.
	repoNoOrigin := newGitRepo(t)
	// Non-git directory.
	plainDir := newPlainDir(t)

	var pCreds, pNoOrigin, pPlain Project
	if code := serveJSON(t, srv, http.MethodPost, "/api/v1/projects", map[string]any{"path": repoCreds}, &pCreds); code != http.StatusCreated {
		t.Fatalf("create pCreds: status=%d", code)
	}
	if pCreds.GitRemoteURL != "https://git.example.com/platform/kws-infra.git" {
		t.Fatalf("pCreds.GitRemoteURL = %q, want credentials stripped", pCreds.GitRemoteURL)
	}

	if code := serveJSON(t, srv, http.MethodPost, "/api/v1/projects", map[string]any{"path": repoNoOrigin}, &pNoOrigin); code != http.StatusCreated {
		t.Fatalf("create pNoOrigin: status=%d", code)
	}
	if pNoOrigin.GitRemoteURL != "" {
		t.Fatalf("pNoOrigin.GitRemoteURL = %q, want empty", pNoOrigin.GitRemoteURL)
	}

	if code := serveJSON(t, srv, http.MethodPost, "/api/v1/projects", map[string]any{"path": plainDir, "git_init_declined": true}, &pPlain); code != http.StatusCreated {
		t.Fatalf("create pPlain: status=%d", code)
	}
	if pPlain.GitRemoteURL != "" {
		t.Fatalf("pPlain.GitRemoteURL = %q, want empty", pPlain.GitRemoteURL)
	}

	// GET /api/v1/projects/{id} carries stripped git_remote_url.
	var gotCreds Project
	if code := serveJSON(t, srv, http.MethodGet, "/api/v1/projects/"+pCreds.ID, nil, &gotCreds); code != http.StatusOK {
		t.Fatalf("get pCreds: status=%d", code)
	}
	if gotCreds.GitRemoteURL != "https://git.example.com/platform/kws-infra.git" {
		t.Fatalf("GET git_remote_url = %q", gotCreds.GitRemoteURL)
	}

	// PATCH /api/v1/projects/{id}: update name, default_model, repo_url.
	var patched Project
	code := serveJSON(t, srv, http.MethodPatch, "/api/v1/projects/"+pCreds.ID, map[string]any{
		"name":          "KWS Infra",
		"default_model": "beta",
		"repo_url":      "https://git.example.com/platform/kws-infra.git",
	}, &patched)
	if code != http.StatusOK {
		t.Fatalf("PATCH project status = %d", code)
	}
	if patched.Name != "KWS Infra" || patched.DefaultModel != "beta" || patched.RepoURL == nil || *patched.RepoURL != "https://git.example.com/platform/kws-infra" {
		t.Fatalf("patched = %+v", patched)
	}

	// PATCH validation: unknown model -> 400, credentialed repo_url -> 400, missing id -> 404.
	var errBody apiErrorBody
	if code := serveJSON(t, srv, http.MethodPatch, "/api/v1/projects/"+pCreds.ID, map[string]any{"default_model": "gamma"}, &errBody); code != http.StatusBadRequest {
		t.Fatalf("PATCH invalid model = %d (%+v), want 400", code, errBody)
	}
	if code := serveJSON(t, srv, http.MethodPatch, "/api/v1/projects/"+pCreds.ID, map[string]any{"repo_url": "https://user:pass@git.example.com/a/b"}, &errBody); code != http.StatusBadRequest {
		t.Fatalf("PATCH credentialed repo_url = %d (%+v), want 400", code, errBody)
	}
	if code := serveJSON(t, srv, http.MethodPatch, "/api/v1/projects/p_999_missing", map[string]any{"name": "nope"}, &errBody); code != http.StatusNotFound {
		t.Fatalf("PATCH missing = %d, want 404", code)
	}

	// Archive one project and verify ?include_archived=1 vs ?include_archived=0.
	if code := serveJSON(t, srv, http.MethodPost, "/api/v1/projects/"+pPlain.ID+"/archive", nil, nil); code != http.StatusOK {
		t.Fatalf("archive pPlain: status=%d", code)
	}
	var allProjects []Project
	if code := serveJSON(t, srv, http.MethodGet, "/api/v1/projects?include_archived=1", nil, &allProjects); code != http.StatusOK {
		t.Fatalf("list include_archived=1: status=%d", code)
	}
	if len(allProjects) != 3 {
		t.Fatalf("include_archived=1 len = %d, want 3", len(allProjects))
	}
	var archivedFound bool
	for _, p := range allProjects {
		if p.ID == pPlain.ID && p.ArchivedAt != nil {
			archivedFound = true
		}
	}
	if !archivedFound {
		t.Fatalf("expected archived project %s in include_archived=1 list: %+v", pPlain.ID, allProjects)
	}

	var activeOnly []Project
	if code := serveJSON(t, srv, http.MethodGet, "/api/v1/projects?include_archived=0", nil, &activeOnly); code != http.StatusOK {
		t.Fatalf("list include_archived=0: status=%d", code)
	}
	if len(activeOnly) != 2 {
		t.Fatalf("include_archived=0 len = %d, want 2", len(activeOnly))
	}
}

func TestProjectCompanionAccessToggleHTTP(t *testing.T) {
	srv := newTestHandlerServer(t)

	repoA := filepath.Join(t.TempDir(), "infra")
	repoB := filepath.Join(t.TempDir(), "kws-infra")
	for _, d := range []string{repoA, repoB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", d, "init").CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v: %s", d, err, out)
		}
	}
	if out, err := exec.Command("git", "-C", repoB, "remote", "add", "origin", "https://tok@git.example.com/platform/kws-infra.git").CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v: %s", err, out)
	}

	var pA, pB Project
	if code := serveJSON(t, srv, http.MethodPost, "/api/v1/projects", map[string]any{"path": repoA}, &pA); code != http.StatusCreated {
		t.Fatalf("create pA: %d", code)
	}
	if code := serveJSON(t, srv, http.MethodPost, "/api/v1/projects", map[string]any{"path": repoB}, &pB); code != http.StatusCreated {
		t.Fatalf("create pB: %d", code)
	}

	// Link as ro.
	var comp map[string]any
	if code := serveJSON(t, srv, http.MethodPost, "/api/v1/projects/"+pA.ID+"/companions", map[string]any{
		"companion_project_id": pB.ID,
		"access":               "ro",
	}, &comp); code != http.StatusOK {
		t.Fatalf("link ro: %d", code)
	}
	if comp["access"] != "ro" || comp["git_remote_url"] != "https://git.example.com/platform/kws-infra.git" {
		t.Fatalf("linked ro companion = %+v", comp)
	}

	// Toggle ro -> rw.
	if code := serveJSON(t, srv, http.MethodPost, "/api/v1/projects/"+pA.ID+"/companions", map[string]any{
		"companion_project_id": pB.ID,
		"access":               "rw",
	}, &comp); code != http.StatusOK {
		t.Fatalf("toggle rw: %d", code)
	}
	if comp["access"] != "rw" {
		t.Fatalf("toggled access = %v, want rw", comp["access"])
	}

	// Verify GET /api/v1/projects/{id}/companions reflects rw and git_remote_url.
	var list []map[string]any
	if code := serveJSON(t, srv, http.MethodGet, "/api/v1/projects/"+pA.ID+"/companions", nil, &list); code != http.StatusOK {
		t.Fatalf("list companions: %d", code)
	}
	if len(list) != 1 || list[0]["access"] != "rw" || list[0]["git_remote_url"] != "https://git.example.com/platform/kws-infra.git" {
		t.Fatalf("companions list = %+v", list)
	}

	// Unlink.
	if code := serveJSON(t, srv, http.MethodDelete, "/api/v1/projects/"+pA.ID+"/companions/"+pB.ID, nil, nil); code != http.StatusNoContent {
		t.Fatalf("unlink: %d", code)
	}
	if code := serveJSON(t, srv, http.MethodGet, "/api/v1/projects/"+pA.ID+"/companions", nil, &list); code != http.StatusOK {
		t.Fatalf("list after unlink: %d", code)
	}
	if len(list) != 0 {
		t.Fatalf("companions after unlink = %+v, want empty", list)
	}
}

func TestCreateProjectAutoDefaultModelFromHealthyEndpoint(t *testing.T) {
	// Probe sorts model IDs alphabetically: bge-embed-small and nomic-embed-text
	// sort before qwen4-35b-a3b-iq4xs, so picking qwen4 proves non-chat models
	// are skipped even when they appear earlier in the sorted model list.
	stub := newModelsStub(t, "bge-embed-small", "nomic-embed-text:latest", "qwen4-35b-a3b-iq4xs", "zz-chat-alt")
	h := freshInstallServer(t)

	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name":     "local-llama",
		"base_url": stub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create endpoint: status = %d, body = %v", code, ep)
	}

	// Empty default_model must resolve to the first chat-capable model from the
	// healthy endpoint, skipping embedding-only models.
	var p Project
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/projects", map[string]any{
		"path": newGitRepo(t),
	}, &p); st != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects status = %d, want 201", st)
	}
	if p.DefaultModel != "qwen4-35b-a3b-iq4xs" {
		t.Fatalf("project.DefaultModel = %q, want %q", p.DefaultModel, "qwen4-35b-a3b-iq4xs")
	}

	// Explicit override still takes precedence over endpoint auto-default.
	var pOverride Project
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/projects", map[string]any{
		"path":          newGitRepo(t),
		"default_model": "zz-chat-alt",
	}, &pOverride); st != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects override status = %d, want 201", st)
	}
	if pOverride.DefaultModel != "zz-chat-alt" {
		t.Fatalf("project.DefaultModel = %q, want %q", pOverride.DefaultModel, "zz-chat-alt")
	}
}

func TestCreateProjectEmptyDefaultModelRejectsWhenNoChatModelOrHarness(t *testing.T) {
	// Case 1: no DefaultModel, no endpoints, no ready CLI harnesses -> 400.
	h := freshInstallServer(t)
	for id := range h.srv.harnesses {
		if id != "native" {
			delete(h.srv.harnesses, id)
		}
	}

	var errBody apiErrorBody
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/projects", map[string]any{
		"path": newGitRepo(t),
	}, &errBody); st != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/projects without models/harnesses status = %d, want 400 (body=%+v)", st, errBody)
	}
	if errBody.Code != "invalid" || !strings.Contains(errBody.Error, "no default model") {
		t.Fatalf("unexpected 400 body = %+v", errBody)
	}

	// Case 2: healthy endpoint with only an embedding model -> still 400.
	embedStub := newModelsStub(t, "nomic-embed-text:latest", "bge-reranker-large")
	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name":     "embed-only",
		"base_url": embedStub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create embed-only endpoint: status = %d, body = %v", code, ep)
	}
	errBody = apiErrorBody{}
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/projects", map[string]any{
		"path": newGitRepo(t),
	}, &errBody); st != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/projects with embed-only endpoint status = %d, want 400 (body=%+v)", st, errBody)
	}
	if errBody.Code != "invalid" || !strings.Contains(errBody.Error, "no default model") {
		t.Fatalf("unexpected embed-only 400 body = %+v", errBody)
	}
}

func TestCreateProjectEmptyDefaultModelAllowedWithReadyCLIHarness(t *testing.T) {
	h := freshInstallServer(t)
	for id := range h.srv.harnesses {
		if id != "native" {
			delete(h.srv.harnesses, id)
		}
	}
	h.srv.harnesses["codex-cli"] = &probeHarness{
		id:             "codex-cli",
		status:         "ready",
		authConfigured: true,
	}

	var p Project
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/projects", map[string]any{
		"path": newCommittedRepo(t),
	}, &p); st != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects with ready CLI harness status = %d, want 201", st)
	}
	if p.DefaultModel != "" {
		t.Fatalf("project.DefaultModel = %q, want empty for CLI-harness-only workspace", p.DefaultModel)
	}

	// Creating a bare thread on that project succeeds and picks codex-cli cleanly.
	var th Thread
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/projects/"+p.ID+"/threads", map[string]any{}, &th); st != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects/%s/threads status = %d, want 201", p.ID, st)
	}
	if th.HarnessID != "codex-cli" {
		t.Fatalf("thread.HarnessID = %q, want codex-cli", th.HarnessID)
	}
}

func TestCreateProjectRejectsEndpointDependentHarnessWithoutEndpoint(t *testing.T) {
	h := freshInstallServer(t)
	for id := range h.srv.harnesses {
		if id != "native" {
			delete(h.srv.harnesses, id)
		}
	}

	// Register a real authenticated endpoint-dependent ACP harness (non-empty
	// ModelPrefix) backed by the test binary's FAKE_ACP_AGENT loop.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	acpH := acpharness.New(
		harness.Manifest{
			ID:          "opencode",
			Name:        "OpenCode",
			Driver:      "acp",
			Command:     self,
			ModelPrefix: "workbench/",
			Env:         map[string]json.RawMessage{"FAKE_ACP_AGENT": json.RawMessage(`"1"`)},
		},
		filepath.Join(h.srv.dataDir, "harness-state"),
		nil,
	)
	authPath := acpH.StateAuthPath()
	if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, []byte(`{"opencode":{"type":"api","key":"sk-test"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.srv.harnesses["opencode"] = acpH

	// Sanity check: the harness really is ready, authenticated, and endpoint-dependent.
	info, err := acpH.Probe(context.Background())
	if err != nil || info.Status != harness.StatusReady || !info.AuthConfigured {
		t.Fatalf("opencode fixture probe = (%+v, %v), want ready + AuthConfigured=true", info, err)
	}
	if !h.srv.harnessUsesEndpoint("opencode") {
		t.Fatal("opencode fixture must report harnessUsesEndpoint=true")
	}

	// Without any inference endpoint, smartDefaultHarness must NOT pick opencode.
	if smart, ok := h.srv.smartDefaultHarness(); ok {
		t.Fatalf("smartDefaultHarness() = (%q, true), want (\"\", false) for endpoint-dependent harness", smart)
	}

	// Project creation with empty default_model must reject with 400 invalid.
	var errBody apiErrorBody
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/projects", map[string]any{
		"path": newCommittedRepo(t),
	}, &errBody); st != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/projects status = %d, want 400 (body=%+v)", st, errBody)
	}
	if errBody.Code != "invalid" || !strings.Contains(errBody.Error, "no default model") {
		t.Fatalf("unexpected 400 body = %+v", errBody)
	}

	// Bare chat creation also stays on native rather than picking an endpoint-dependent harness.
	var chat Thread
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/chats", map[string]any{"title": "bare"}, &chat); st != http.StatusCreated {
		t.Fatalf("POST /api/v1/chats status = %d, want 201", st)
	}
	if chat.HarnessID != harness.NativeID {
		t.Fatalf("chat.HarnessID = %q, want %q", chat.HarnessID, harness.NativeID)
	}
}

func TestHarnessUsesEndpointMetadataAndCustomACPFallback(t *testing.T) {
	h := freshInstallServer(t)
	for id := range h.srv.harnesses {
		if id != "native" {
			delete(h.srv.harnesses, id)
		}
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	customEndpointACP := acpharness.New(
		harness.Manifest{
			ID:          "custom-acp",
			Name:        "Custom Endpoint ACP",
			Driver:      "acp",
			Command:     self,
			ModelPrefix: "workbench/",
			Env:         map[string]json.RawMessage{"FAKE_ACP_AGENT": json.RawMessage(`"1"`)},
		},
		filepath.Join(h.srv.dataDir, "harness-state"),
		nil,
	)
	customProviderACP := acpharness.New(
		harness.Manifest{
			ID:      "custom-provider",
			Name:    "Custom Provider ACP",
			Driver:  "acp",
			Command: self,
			Env:     map[string]json.RawMessage{"FAKE_ACP_AGENT": json.RawMessage(`"1"`)},
		},
		filepath.Join(h.srv.dataDir, "harness-state"),
		nil,
	)
	h.srv.harnesses["custom-acp"] = customEndpointACP
	h.srv.harnesses["custom-provider"] = customProviderACP

	// GET /api/v1/harnesses must stamp uses_endpoint directly from server
	// harnessUsesEndpoint() and explicitly serialize false on the wire (never
	// omitting uses_endpoint when false).
	req := httptest.NewRequest(http.MethodGet, "/api/v1/harnesses", nil)
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/harnesses status = %d, want 200", rec.Code)
	}
	var rawItems []map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &rawItems); err != nil {
		t.Fatalf("decode raw harnesses: %v", err)
	}
	rawByID := map[string]map[string]json.RawMessage{}
	for _, item := range rawItems {
		var id string
		if err := json.Unmarshal(item["id"], &id); err == nil {
			rawByID[id] = item
		}
	}
	if string(rawByID["native"]["uses_endpoint"]) != "true" {
		t.Errorf("native raw uses_endpoint = %q, want explicit true", string(rawByID["native"]["uses_endpoint"]))
	}
	if string(rawByID["custom-acp"]["uses_endpoint"]) != "true" {
		t.Errorf("custom-acp raw uses_endpoint = %q, want explicit true", string(rawByID["custom-acp"]["uses_endpoint"]))
	}
	if string(rawByID["custom-provider"]["uses_endpoint"]) != "false" {
		t.Errorf("custom-provider raw uses_endpoint = %q, want explicit false (never omitted)", string(rawByID["custom-provider"]["uses_endpoint"]))
	}

	var list []harness.Info
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode harnesses: %v", err)
	}
	byID := map[string]harness.Info{}
	for _, info := range list {
		byID[info.ID] = info
	}
	if !byID["native"].UsesEndpoint {
		t.Errorf("native.UsesEndpoint = false, want true")
	}
	if !byID["custom-acp"].UsesEndpoint {
		t.Errorf("custom-acp.UsesEndpoint = false, want true (non-empty ModelPrefix)")
	}
	if byID["custom-provider"].UsesEndpoint {
		t.Errorf("custom-provider.UsesEndpoint = true, want false (empty ModelPrefix)")
	}

	// With only the endpoint-dependent custom-acp harness and zero endpoints,
	// smartDefaultHarness must not select it and POST /api/v1/projects with
	// empty default_model must reject with 400.
	delete(h.srv.harnesses, "custom-provider")
	if smart, ok := h.srv.smartDefaultHarness(); ok {
		t.Fatalf("smartDefaultHarness() = (%q, true), want (\"\", false)", smart)
	}
	var errBody apiErrorBody
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/projects", map[string]any{
		"path": newCommittedRepo(t),
	}, &errBody); st != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/projects status = %d, want 400 (body=%+v)", st, errBody)
	}
	if errBody.Code != "invalid" || !strings.Contains(errBody.Error, "no default model") {
		t.Fatalf("unexpected 400 body = %+v", errBody)
	}
}

func TestCreateProjectGitInitUnbornHeadRootThreadSucceeds(t *testing.T) {
	srv := newTestHandlerServer(t)
	dir := newPlainDir(t)

	var p Project
	if st := serveJSON(t, srv, http.MethodPost, "/api/v1/projects", map[string]any{
		"path":               dir,
		"git_init_confirmed": true,
	}, &p); st != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects git_init_confirmed status = %d, want 201", st)
	}
	if !p.IsGitRepo {
		t.Fatal("expected IsGitRepo=true after git_init_confirmed")
	}

	// Default worktree strategy fails on unborn HEAD (0 commits).
	var wtErr apiErrorBody
	if st := serveJSON(t, srv, http.MethodPost, "/api/v1/projects/"+p.ID+"/threads", map[string]any{}, &wtErr); st == http.StatusCreated {
		t.Fatal("expected default worktree strategy to fail on unborn HEAD")
	}

	// Root workspace strategy succeeds immediately on the freshly git init'd repo.
	var th Thread
	if st := serveJSON(t, srv, http.MethodPost, "/api/v1/projects/"+p.ID+"/threads", map[string]any{
		"workspace_strategy": map[string]any{"type": "root"},
	}, &th); st != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects/%s/threads with root strategy status = %d, want 201", p.ID, st)
	}
	if th.WorkspaceStrategy != "root" || th.WorktreePath != dir || th.Branch == "" {
		t.Fatalf("root thread on unborn HEAD = %+v, want strategy=root worktree=%q non-empty branch", th, dir)
	}
}

func TestCreateThreadPinsEndpointID(t *testing.T) {
	stubA := newModelsStub(t, "model-a")
	stubB := newModelsStub(t, "model-b")
	h := freshInstallServer(t)

	codeA, epA := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name":     "default",
		"base_url": stubA.base(),
	})
	if codeA != http.StatusCreated {
		t.Fatalf("create endpoint A: status=%d body=%v", codeA, epA)
	}
	codeB, epB := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name":     "secondary",
		"base_url": stubB.base(),
	})
	if codeB != http.StatusCreated {
		t.Fatalf("create endpoint B: status=%d body=%v", codeB, epB)
	}
	epBID := str(epB, "id")

	var p Project
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/projects", map[string]any{
		"path":          newCommittedRepo(t),
		"default_model": "model-b",
	}, &p); st != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects status = %d, want 201", st)
	}

	var th Thread
	if st := serveJSON(t, h.srv, http.MethodPost, "/api/v1/projects/"+p.ID+"/threads", map[string]any{
		"model_override": "model-b",
		"endpoint_id":    epBID,
	}, &th); st != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects/%s/threads status = %d, want 201", p.ID, st)
	}
	if th.EndpointID == nil || *th.EndpointID != epBID {
		t.Fatalf("thread.EndpointID = %v, want %q", th.EndpointID, epBID)
	}
	if th.ModelOverride == nil || *th.ModelOverride != "model-b" {
		t.Fatalf("thread.ModelOverride = %v, want model-b", th.ModelOverride)
	}

	// Verify first turn routes to Endpoint B (model-b), NOT preferred Endpoint A.
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+th.ID+"/messages", map[string]any{
		"text": "hello from secondary endpoint",
	})
	if code != http.StatusAccepted {
		t.Fatalf("first message status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" || str(done, "model") != "model-b" {
		t.Fatalf("turn = %v, want finished on model-b", done)
	}
	if !strings.Contains(stubB.body(1), `"model":"model-b"`) {
		t.Fatalf("stubB wire body = %s, want model-b routed to endpoint B", stubB.body(1))
	}
}
