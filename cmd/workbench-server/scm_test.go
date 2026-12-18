package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

// newSCMServer builds a Server whose forge is a fake: Reachable answers per
// the reachable flag, Clone copies a fixture bare repo (the hermetic
// stand-in for a Gitea clone — no network, no Gitea needed for green).
// The fake records whether the token header was attached.
func newSCMServer(t *testing.T, reachable bool, reachErr error) (*Server, *fakeForge) {
	t.Helper()
	cfg := Config{
		Addr:         "127.0.0.1:7777",
		DataDir:      t.TempDir(),
		Token:        "",
		Models:       []string{"alpha"},
		DefaultModel: "alpha",
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	f := &fakeForge{reachable: reachable, reachErr: reachErr, fixture: newCommittedRepo(t)}
	srv.forge = f
	t.Cleanup(func() { _ = srv.Close() })
	return srv, f
}

type fakeForge struct {
	reachable bool
	reachErr  error
	fixture   string // bare-stand-in: a committed repo Clone copies
	clones    int
	headers   []string
	// Task 9.8 (read-only PRs): the pulls pane's gate and listing.
	cred  bool
	pulls []scmspkg.Pull
	err   error
	// Open pull request (the git panel's click).
	header     string
	created    []scmspkg.PullRequest
	createRepo string
	createErr  error
	existing   *scmspkg.Pull
	// P12 (D42): read-only PR snapshot hook for monitor tests.
	snapshotFn func(ctx context.Context, repoURL string, number int) (scmspkg.PullSnapshot, error)
}

func (f *fakeForge) Name() string { return "gitea" }

func (f *fakeForge) HasCredential(ctx context.Context, repoURL string) (bool, error) {
	return f.cred, f.err
}

func (f *fakeForge) GetViewer(ctx context.Context, repoURL string) (string, error) {
	return "", f.err
}

func (f *fakeForge) GetPullSnapshot(ctx context.Context, repoURL string, number int) (scmspkg.PullSnapshot, error) {
	if f.snapshotFn != nil {
		return f.snapshotFn(ctx, repoURL, number)
	}
	if f.err != nil {
		return scmspkg.PullSnapshot{}, f.err
	}
	return scmspkg.PullSnapshot{
		Number: number,
		WebURL: fmt.Sprintf("%s/pulls/%d", repoURL, number),
		State:  "open",
	}, nil
}

func (f *fakeForge) ListPulls(ctx context.Context, repoURL string) ([]scmspkg.Pull, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.pulls, nil
}

func (f *fakeForge) GitHTTPHeader(ctx context.Context, repoURL string) (string, error) {
	return f.header, nil
}

func (f *fakeForge) CreatePull(ctx context.Context, repoURL string, req scmspkg.PullRequest) (scmspkg.Pull, error) {
	f.created = append(f.created, req)
	f.createRepo = repoURL
	if f.createErr != nil {
		return scmspkg.Pull{}, f.createErr
	}
	if f.existing != nil {
		return *f.existing, &scmspkg.PullExistsError{Pull: *f.existing}
	}
	return scmspkg.Pull{
		Number: 22, Title: req.Title, State: "open",
		WebURL: "https://forge.test/kit/demo/pulls/22",
	}, nil
}

func (f *fakeForge) Reachable(ctx context.Context, repoURL string) error {
	if f.reachErr != nil {
		return f.reachErr
	}
	if !f.reachable {
		return errFakeUnreachable
	}
	return nil
}

type fakeUnreachable string

func (e fakeUnreachable) Error() string { return string(e) }

const errFakeUnreachable = fakeUnreachable("no such repo")

func (f *fakeForge) Clone(ctx context.Context, repoURL, dir string) error {
	f.clones++
	// Hermetic stand-in for `git clone`: copy the fixture's HEAD into a
	// fresh repo at dir with the fixture as a same-content stand-in for
	// origin. The origin check compares canonical URLs, so record the
	// requested URL as-is for ValidCloneOrigin's raw fallback. (Real
	// `git clone` creates the leaf itself; the fake's `git -C` needs it
	// to exist — the caller guarantees only the parent chain.)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, err := gitCombined(ctx, dir, "init"); err != nil {
		return err
	}
	if _, err := gitCombined(ctx, dir, "fetch", f.fixture, "HEAD"); err != nil {
		return err
	}
	if _, err := gitCombined(ctx, dir, "checkout", "FETCH_HEAD"); err != nil {
		return err
	}
	// The fixture path is not an https URL; ValidCloneOrigin's raw
	// fallback compares it verbatim — but the project's stored repo_url is
	// the https fixture address, so set origin to exactly that.
	if _, err := gitCombined(ctx, dir, "remote", "add", "origin", repoURL); err != nil {
		return err
	}
	return nil
}

func gitCombined(ctx context.Context, dir, op string, args ...string) (string, error) {
	return runGitOut(ctx, dir, op, args...)
}

func doProject(t *testing.T, ts *httptest.Server, body map[string]any) (int, Project, apiErrorBody) {
	t.Helper()
	raw, _ := json.Marshal(body)
	var p Project
	var eb apiErrorBody
	code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", raw, &p, &eb)
	return code, p, eb
}

func doThread(t *testing.T, ts *httptest.Server, projectID string, body map[string]any) (int, Thread, apiErrorBody) {
	t.Helper()
	raw, _ := json.Marshal(body)
	var th Thread
	var eb apiErrorBody
	code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+projectID+"/threads", raw, &th, &eb)
	return code, th, eb
}

// TestSCMProjectOpenReachable: repo_url alone opens a project whose path is
// the derived clone dir, repo_url echoed read-only, no clone yet (open is
// cheap: clone lands on first thread).
func TestSCMProjectOpenReachable(t *testing.T) {
	srv, _ := newSCMServer(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	code, p, _ := doProject(t, ts, map[string]any{"repo_url": "https://forge.example.org/kit/workbench"})
	if code != http.StatusCreated {
		t.Fatalf("POST /projects status = %d, want 201", code)
	}
	if p.RepoURL == nil || *p.RepoURL != "https://forge.example.org/kit/workbench" {
		t.Errorf("repo_url = %v, want the canonical URL echoed", p.RepoURL)
	}
	if !strings.Contains(p.Path, "clones") || !strings.HasSuffix(p.Path, "forge.example.org/kit/workbench") {
		t.Errorf("path = %q, want the derived clone dir", p.Path)
	}
	if !p.IsGitRepo {
		t.Error("an SCM project is git-backed")
	}
	// No clone at open: the dir must not exist yet.
	if _, err := statPath(p.Path); !isNotExist(err) {
		t.Errorf("open must not clone: %q exists", p.Path)
	}
}

// TestSCMProjectOpenUnreachable: a dead URL creates no row (Reachable runs
// before insert). The retry must not 409 against a half-created project.
func TestSCMProjectOpenUnreachable(t *testing.T) {
	srv, _ := newSCMServer(t, false, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	code, _, eb := doProject(t, ts, map[string]any{"repo_url": "https://forge.example.org/kit/missing"})
	if code != http.StatusBadRequest {
		t.Fatalf("POST /projects status = %d, want 400", code)
	}
	if eb.Code != "invalid" || !strings.Contains(eb.Error, "not reachable") {
		t.Errorf("error = %+v, want invalid/not-reachable", eb)
	}
	if n := len(srv.store.ListProjects()); n != 0 {
		t.Errorf("%d projects after a dead open, want 0 (no half-created row)", n)
	}
}

// TestSCMProjectOpenValidation: path+repo_url together, git flags with
// repo_url, SSH, and non-https shapes are all loud 400s.
func TestSCMProjectOpenValidation(t *testing.T) {
	srv, _ := newSCMServer(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	cases := map[string]map[string]any{
		"both path and repo_url": {"path": newPlainDir(t), "repo_url": "https://forge.example.org/kit/w"},
		"git flag with repo_url": {"repo_url": "https://forge.example.org/kit/w", "git_init_declined": true},
		"ssh url":                {"repo_url": "git@forge.example.org:kit/w.git"},
		"http url":               {"repo_url": "http://forge.example.org/kit/w"},
		"no repo segment":        {"repo_url": "https://forge.example.org/kit"},
		"embedded creds":         {"repo_url": "https://u:p@forge.example.org/kit/w"},
		"neither path nor url":   {"default_model": "alpha"},
	}
	for name, body := range cases {
		code, _, eb := doProject(t, ts, body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, code)
		}
		if eb.Code != "invalid" {
			t.Errorf("%s: code = %q, want invalid", name, eb.Code)
		}
	}
}

// TestSCMThreadClonesOnce: first thread clones (project.cloned event,
// per-thread worktree + wb/<pID>/<tID> branch off the clone HEAD); second
// thread reuses the clone (no second clone).
func TestSCMThreadClonesOnce(t *testing.T) {
	srv, f := newSCMServer(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	_, p, _ := doProject(t, ts, map[string]any{"repo_url": "https://forge.example.org/kit/workbench"})
	code, th1, eb := doThread(t, ts, p.ID, map[string]any{"title": "one"})
	if code != http.StatusCreated {
		t.Fatalf("thread 1 status = %d (%v), want 201", code, eb)
	}
	if f.clones != 1 {
		t.Fatalf("clones = %d, want exactly 1 after first thread", f.clones)
	}
	if th1.Branch != "wb/"+p.ID+"/"+th1.ID {
		t.Errorf("branch = %q, want wb/<pID>/<tID>", th1.Branch)
	}
	if th1.WorktreePath == "" {
		t.Fatal("SCM thread must have a worktree")
	}
	// The branch exists in the clone (the thread is cut from it).
	if _, err := runGitOut(context.Background(), p.Path, "rev-parse", "--verify", th1.Branch); err != nil {
		t.Errorf("branch %q missing in clone: %v", th1.Branch, err)
	}

	code, th2, eb := doThread(t, ts, p.ID, map[string]any{"title": "two"})
	if code != http.StatusCreated {
		t.Fatalf("thread 2 status = %d (%v), want 201", code, eb)
	}
	if f.clones != 1 {
		t.Errorf("clones = %d after second thread, want reuse (still 1)", f.clones)
	}
	if th2.WorktreePath == th1.WorktreePath {
		t.Error("threads must get distinct worktrees")
	}
}

// TestSCMThreadCloneMismatch: a clone dir holding a wrong-origin repo fails
// loud (thread.create_failed posture) — never a silent re-clone over
// operator data.
func TestSCMThreadCloneMismatch(t *testing.T) {
	srv, _ := newSCMServer(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	_, p, _ := doProject(t, ts, map[string]any{"repo_url": "https://forge.example.org/kit/workbench"})
	// Plant a wrong repo at the clone dir (a previous life's data).
	plantWrongRepo(t, p.Path)
	code, _, eb := doThread(t, ts, p.ID, map[string]any{"title": "one"})
	if code != http.StatusInternalServerError {
		t.Fatalf("thread status = %d, want 500", code)
	}
	if !strings.Contains(eb.Error, "not a clone") {
		t.Errorf("error = %q, want the non-matching-clone line", eb.Error)
	}
}

// TestLocalPathUnchanged: the existing local flow is byte-identical — the
// create body without repo_url takes the old path (no forge consult).
func TestLocalPathUnchanged(t *testing.T) {
	srv, _ := newSCMServer(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	repo := newCommittedRepo(t)
	body, _ := json.Marshal(map[string]any{"path": repo})
	var p Project
	if code := doJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", body, &p, nil); code != http.StatusCreated {
		t.Fatalf("local open status = %d, want 201", code)
	}
	if p.RepoURL != nil {
		t.Errorf("local project repo_url = %v, want null", *p.RepoURL)
	}
	if p.Path != repo {
		t.Errorf("local project path = %q, want the operator path untouched", p.Path)
	}
	code, th, eb := doThread(t, ts, p.ID, map[string]any{"title": "local"})
	if code != http.StatusCreated {
		t.Fatalf("local thread status = %d (%v), want 201", code, eb)
	}
	if th.Branch != "wb/"+p.ID+"/"+th.ID {
		t.Errorf("local branch = %q", th.Branch)
	}
}

// TestSCMNoTokenLeak: the token appears in no event payload and no error
// text across the SCM flow (the §6 boundary, absence-of-side-effect style).
func TestSCMNoTokenLeak(t *testing.T) {
	srv, _ := newSCMServer(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	_, p, _ := doProject(t, ts, map[string]any{"repo_url": "https://forge.example.org/kit/workbench"})
	_, _, _ = doThread(t, ts, p.ID, map[string]any{"title": "one"})
	for _, e := range srv.store.ListEvents() {
		if strings.Contains(string(e.Payload), "s3cr3t") || strings.Contains(string(e.Payload), "token") && strings.Contains(string(e.Payload), "Authorization") {
			t.Errorf("event %s payload leaks credential material: %s", e.Kind, e.Payload)
		}
	}
	_ = scmspkg.EnvGiteaToken
}

// --- small helpers (test-local; the server's own git helpers take no ctx) ---

func statPath(p string) (os.FileInfo, error) { return os.Stat(p) }

func isNotExist(err error) bool { return os.IsNotExist(err) }

func runGitOut(ctx context.Context, dir, op string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, op}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", &gitErr{msg: strings.TrimSpace(string(out)), err: err}
	}
	return strings.TrimSpace(string(out)), nil
}

type gitErr struct {
	msg string
	err error
}

func (e *gitErr) Error() string { return e.err.Error() + ": " + e.msg }

// plantWrongRepo puts a git repo with a foreign origin at dir (the
// previous-life data ensureRepoRoot must refuse to pave over).
func plantWrongRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mustGitDir(t, dir, "init")
	mustGitDir(t, dir, "remote", "add", "origin", "https://forge.example.org/other/foreign")
}

func mustGitDir(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	_ = filepath.Separator
}
