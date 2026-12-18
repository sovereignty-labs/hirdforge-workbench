package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/auth"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

func postPathSuggest(t *testing.T, srv *Server, body map[string]any, headers ...[2]string) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/paths/suggest", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	for _, kv := range headers {
		req.Header.Set(kv[0], kv[1])
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeSuggestions(t *testing.T, rec *httptest.ResponseRecorder) []pathSuggestion {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp pathSuggestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, rec.Body.String())
	}
	return resp.Suggestions
}

func newPathSuggestTestServer(t *testing.T, roots []string, token string) *Server {
	t.Helper()
	cfg := Config{
		DataDir:     t.TempDir(),
		Token:       token,
		BrowseRoots: roots,
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func TestPathSuggestOrderingGitTaggingAndCap(t *testing.T) {
	root := t.TempDir()
	// Plain folders
	for _, name := range []string{"alpha-dir", "beta-dir", "zeta-dir"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
	}
	// Git repo (.git directory)
	gitDir := filepath.Join(root, "gamma-repo")
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir git repo: %v", err)
	}
	// Git worktree (.git file)
	wtDir := filepath.Join(root, "delta-worktree")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: ../gamma-repo/.git/worktrees/delta\n"), 0o644); err != nil {
		t.Fatalf("write .git file: %v", err)
	}
	// Recent project (plain non-git folder, must still sort before non-recent git repos)
	recentDir := filepath.Join(root, "omega-recent")
	if err := os.Mkdir(recentDir, 0o755); err != nil {
		t.Fatalf("mkdir recent: %v", err)
	}

	srv := newPathSuggestTestServer(t, []string{root}, "")
	if _, err := srv.store.CreateProject(Project{
		Name:      "omega-recent",
		Path:      recentDir,
		IsGitRepo: false,
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	rec := postPathSuggest(t, srv, map[string]any{"prefix": root + string(filepath.Separator)})
	got := decodeSuggestions(t, rec)

	wantOrder := []struct {
		name   string
		git    bool
		recent bool
	}{
		{"omega-recent", false, true},
		{"delta-worktree", true, false},
		{"gamma-repo", true, false},
		{"alpha-dir", false, false},
		{"beta-dir", false, false},
		{"zeta-dir", false, false},
	}
	if len(got) != len(wantOrder) {
		t.Fatalf("got %d suggestions (%+v), want %d", len(got), got, len(wantOrder))
	}
	for i, w := range wantOrder {
		if got[i].Name != w.name || got[i].IsGitRepo != w.git || got[i].Recent != w.recent {
			t.Errorf("suggestion[%d] = %+v, want {Name:%s IsGitRepo:%v Recent:%v}", i, got[i], w.name, w.git, w.recent)
		}
	}

	// Verify 8-item cap with 20+ directories.
	manyRoot := t.TempDir()
	for i := 0; i < 20; i++ {
		if err := os.Mkdir(filepath.Join(manyRoot, fmt.Sprintf("proj-%02d", i)), 0o755); err != nil {
			t.Fatalf("mkdir proj-%02d: %v", i, err)
		}
	}
	srvCap := newPathSuggestTestServer(t, []string{manyRoot}, "")
	recCap := postPathSuggest(t, srvCap, map[string]any{"prefix": manyRoot + string(filepath.Separator)})
	gotCap := decodeSuggestions(t, recCap)
	if len(gotCap) != pathSuggestMaxResults {
		t.Fatalf("got %d suggestions, want cap %d", len(gotCap), pathSuggestMaxResults)
	}
}

func TestPathSuggestSecurityBoundaries(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	if err := os.Mkdir(filepath.Join(root, "visible-repo"), 0o755); err != nil {
		t.Fatalf("mkdir visible: %v", err)
	}
	if err := os.Mkdir(filepath.Join(root, ".hidden-dir"), 0o755); err != nil {
		t.Fatalf("mkdir hidden: %v", err)
	}
	if err := os.Mkdir(filepath.Join(outside, "secret-outside"), 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	// Symlink inside root pointing outside root.
	escapeLink := filepath.Join(root, "escape-link")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// Unreadable regular file inside root — must NEVER be opened or read.
	unreadable := filepath.Join(root, "unreadable.txt")
	if err := os.WriteFile(unreadable, []byte("top-secret-file-contents"), 0o000); err != nil {
		t.Fatalf("write unreadable: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

	srv := newPathSuggestTestServer(t, []string{root}, "")

	// 1. Traversal (..) and NUL bytes rejected with 400.
	for _, bad := range []string{
		"..",
		"../etc",
		root + "/../etc",
		root + "/visible-repo/../../etc",
		`foo\..\bar`,
		root + "/bad\x00name",
	} {
		rec := postPathSuggest(t, srv, map[string]any{"prefix": bad})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("prefix %q: status = %d, want 400; body=%s", bad, rec.Code, rec.Body.String())
		}
	}

	// 2. Outside-root paths rejected with 403.
	for _, forbidden := range []string{
		"/",
		"/etc",
		"/etc/",
		"/proc",
		"/root",
		outside,
		outside + string(filepath.Separator),
	} {
		rec := postPathSuggest(t, srv, map[string]any{"prefix": forbidden})
		if rec.Code != http.StatusForbidden {
			t.Errorf("outside prefix %q: status = %d, want 403; body=%s", forbidden, rec.Code, rec.Body.String())
		}
	}

	// 3. Root parameter outside authorized roots rejected with 403.
	recBadRoot := postPathSuggest(t, srv, map[string]any{"root": outside, "prefix": ""})
	if recBadRoot.Code != http.StatusForbidden {
		t.Errorf("outside root: status = %d, want 403; body=%s", recBadRoot.Code, recBadRoot.Body.String())
	}

	// 4. Symlink escape is omitted from directory listing AND rejected when traversed directly.
	recList := postPathSuggest(t, srv, map[string]any{"prefix": root + string(filepath.Separator)})
	listed := decodeSuggestions(t, recList)
	if len(listed) != 1 || listed[0].Name != "visible-repo" {
		t.Fatalf("expected only [visible-repo] (hidden, symlink escape, and regular file excluded), got %+v", listed)
	}

	recEscape := postPathSuggest(t, srv, map[string]any{"prefix": escapeLink + string(filepath.Separator)})
	if recEscape.Code != http.StatusForbidden {
		t.Errorf("traversing symlink escape: status = %d, want 403; body=%s", recEscape.Code, recEscape.Body.String())
	}

	// 5. Hidden dot-directory IS shown only when user explicitly types a leading '.' segment.
	recHidden := postPathSuggest(t, srv, map[string]any{"prefix": filepath.Join(root, ".hid")})
	gotHidden := decodeSuggestions(t, recHidden)
	if len(gotHidden) != 1 || gotHidden[0].Name != ".hidden-dir" {
		t.Fatalf("explicit dot prefix expected [.hidden-dir], got %+v", gotHidden)
	}
}

func TestPathSuggestB1SystemPathExclusionAndHiddenRecentProjects(t *testing.T) {
	// Even if system directories are explicitly configured as BrowseRoots,
	// authorizedBrowseRoots MUST exclude them canonically.
	srvSys := newPathSuggestTestServer(t, []string{"/", "/etc", "/proc", "/sys", "/dev", "/root"}, "")
	if roots := srvSys.authorizedBrowseRoots(); len(roots) != 0 {
		t.Fatalf("system dirs leaked into authorizedBrowseRoots: %v", roots)
	}
	for _, sysPath := range []string{"/etc", "/etc/", "/proc", "/proc/", "/sys", "/dev", "/root"} {
		rec := postPathSuggest(t, srvSys, map[string]any{"prefix": sysPath})
		if rec.Code != http.StatusOK && rec.Code != http.StatusForbidden {
			t.Fatalf("unexpected status %d for %q", rec.Code, sysPath)
		}
		if rec.Code == http.StatusOK {
			got := decodeSuggestions(t, rec)
			if len(got) != 0 {
				t.Fatalf("expected 0 suggestions for excluded system path %q, got %+v", sysPath, got)
			}
		}
	}

	// Hidden recent projects must be filtered consistently across empty,
	// relative, and absolute prefixes unless the user explicitly types a
	// leading '.' segment.
	root := t.TempDir()
	visibleProj := filepath.Join(root, "visible-app")
	hiddenProj := filepath.Join(root, ".secret-recent")
	if err := os.MkdirAll(visibleProj, 0o755); err != nil {
		t.Fatalf("mkdir visible: %v", err)
	}
	if err := os.MkdirAll(hiddenProj, 0o755); err != nil {
		t.Fatalf("mkdir hidden: %v", err)
	}

	srv := newPathSuggestTestServer(t, []string{root}, "")
	if _, err := srv.store.CreateProject(Project{Name: "visible-app", Path: visibleProj}); err != nil {
		t.Fatalf("create visible proj: %v", err)
	}
	if _, err := srv.store.CreateProject(Project{Name: ".secret-recent", Path: hiddenProj}); err != nil {
		t.Fatalf("create hidden proj: %v", err)
	}

	// Empty prefix: hidden recent project excluded.
	gotEmpty := decodeSuggestions(t, postPathSuggest(t, srv, map[string]any{"prefix": ""}))
	for _, item := range gotEmpty {
		if item.Name == ".secret-recent" || item.Path == hiddenProj {
			t.Fatalf("hidden recent project leaked on empty prefix: %+v", gotEmpty)
		}
	}

	// Relative prefix without leading '.': hidden recent project excluded.
	gotRel := decodeSuggestions(t, postPathSuggest(t, srv, map[string]any{"prefix": "secret"}))
	if len(gotRel) != 0 {
		t.Fatalf("hidden recent project leaked on non-dot relative prefix: %+v", gotRel)
	}

	// Explicit leading '.' segment: hidden recent project IS returned and marked recent.
	gotDot := decodeSuggestions(t, postPathSuggest(t, srv, map[string]any{"prefix": ".sec"}))
	if len(gotDot) != 1 || gotDot[0].Name != ".secret-recent" || !gotDot[0].Recent {
		t.Fatalf("expected [.secret-recent (recent)] on explicit dot prefix, got %+v", gotDot)
	}
}

func TestPathSuggestAuthAndRoleGate(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "repo-a"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Bearer token mode: unauthenticated gets 401, valid token gets 200.
	srv := newPathSuggestTestServer(t, []string{root}, "secret-operator-token")
	unauth := postPathSuggest(t, srv, map[string]any{"prefix": ""})
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", unauth.Code)
	}
	authed := postPathSuggest(t, srv, map[string]any{"prefix": ""}, [2]string{"Authorization", "Bearer secret-operator-token"})
	got := decodeSuggestions(t, authed)
	if len(got) != 1 || got[0].Name != "repo-a" {
		t.Fatalf("authed suggestions = %+v, want [repo-a]", got)
	}

	// Multi-user mode: viewer/member rejected with 403, owner allowed with 200.
	mSrv := newPathSuggestTestServer(t, []string{root}, "")
	hash, err := auth.HashPassword("StrongPassword123!")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	owner, err := mSrv.store.CreateUser(storepkg.User{
		Username:     "owner",
		DisplayName:  "Owner",
		Role:         string(auth.RoleOwner),
		PasswordHash: hash,
	})
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	member, err := mSrv.store.CreateUser(storepkg.User{
		Username:     "member",
		DisplayName:  "Member",
		Role:         string(auth.RoleMember),
		PasswordHash: hash,
	})
	if err != nil {
		t.Fatalf("CreateUser member: %v", err)
	}

	makeCookie := func(userID string) (*http.Cookie, string) {
		token, err := auth.GenerateToken()
		if err != nil {
			t.Fatalf("GenerateToken: %v", err)
		}
		csrf, err := auth.GenerateToken()
		if err != nil {
			t.Fatalf("GenerateToken csrf: %v", err)
		}
		if _, err := mSrv.store.CreateAuthSession(storepkg.AuthSession{
			UserID:    userID,
			TokenHash: hashSessionToken(token),
			CSRFToken: csrf,
			ExpiresAt: "2099-01-01T00:00:00Z",
		}); err != nil {
			t.Fatalf("CreateAuthSession: %v", err)
		}
		return &http.Cookie{Name: multiUserSessionCookieName, Value: token}, csrf
	}

	memberCookie, memberCSRF := makeCookie(member.ID)
	reqMember := httptest.NewRequest(http.MethodPost, "/api/v1/paths/suggest", bytes.NewReader([]byte(`{"prefix":""}`)))
	reqMember.Header.Set("Content-Type", "application/json")
	reqMember.Header.Set("X-CSRF-Token", memberCSRF)
	reqMember.AddCookie(memberCookie)
	recMember := httptest.NewRecorder()
	mSrv.Handler().ServeHTTP(recMember, reqMember)
	if recMember.Code != http.StatusForbidden {
		t.Fatalf("member status = %d, want 403; body=%s", recMember.Code, recMember.Body.String())
	}

	ownerCookie, ownerCSRF := makeCookie(owner.ID)
	reqOwner := httptest.NewRequest(http.MethodPost, "/api/v1/paths/suggest", bytes.NewReader([]byte(`{"prefix":""}`)))
	reqOwner.Header.Set("Content-Type", "application/json")
	reqOwner.Header.Set("X-CSRF-Token", ownerCSRF)
	reqOwner.AddCookie(ownerCookie)
	recOwner := httptest.NewRecorder()
	mSrv.Handler().ServeHTTP(recOwner, reqOwner)
	gotOwner := decodeSuggestions(t, recOwner)
	if len(gotOwner) != 1 || gotOwner[0].Name != "repo-a" {
		t.Fatalf("owner suggestions = %+v, want [repo-a]", gotOwner)
	}
}

func TestPathSuggestB1SymlinkToHiddenDirectoryExcluded(t *testing.T) {
	root := t.TempDir()
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("EvalSymlinks root: %v", err)
	}
	visibleDir := filepath.Join(root, "alpha-visible")
	hiddenTarget := filepath.Join(root, ".secret-vault")
	hiddenNested := filepath.Join(root, ".hidden-parent", "nested-repo")
	for _, d := range []string{visibleDir, hiddenTarget, hiddenNested} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	// Visible symlinks pointing to hidden directories inside the authorized root.
	linkToHidden := filepath.Join(root, "public-link")
	linkToHiddenNested := filepath.Join(root, "nested-link")
	if err := os.Symlink(hiddenTarget, linkToHidden); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(hiddenNested, linkToHiddenNested); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	srv := newPathSuggestTestServer(t, []string{root}, "")
	// Register the visible symlink as a recent project too — its canonical path is hidden.
	if _, err := srv.store.CreateProject(storepkg.Project{
		Name: "public-link",
		Path: linkToHidden,
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Default empty prefix must NOT reveal visible symlinks whose canonical targets are hidden.
	rec := postPathSuggest(t, srv, map[string]any{"prefix": ""})
	got := decodeSuggestions(t, rec)
	for _, s := range got {
		if strings.Contains(s.Path, ".secret-vault") || strings.Contains(s.Path, ".hidden-parent") {
			t.Fatalf("hidden symlink target leaked in default suggestions: %+v", got)
		}
	}
	if len(got) != 1 || got[0].Name != "alpha-visible" {
		t.Fatalf("default suggestions = %+v, want only [alpha-visible]", got)
	}

	// Typing the visible symlink name prefix must still NOT reveal the hidden target.
	rec2 := postPathSuggest(t, srv, map[string]any{"prefix": "public"})
	got2 := decodeSuggestions(t, rec2)
	if len(got2) != 0 {
		t.Fatalf("prefix 'public' leaked symlink to hidden dir: %+v", got2)
	}
	rec3 := postPathSuggest(t, srv, map[string]any{"prefix": "nested"})
	got3 := decodeSuggestions(t, rec3)
	if len(got3) != 0 {
		t.Fatalf("prefix 'nested' leaked symlink to nested hidden dir: %+v", got3)
	}

	// Explicitly typing a leading '.' segment allows browsing .secret-vault.
	recDot := postPathSuggest(t, srv, map[string]any{"prefix": filepath.Join(resolvedRoot, ".sec")})
	gotDot := decodeSuggestions(t, recDot)
	found := false
	for _, s := range gotDot {
		if s.Path == filepath.Join(resolvedRoot, ".secret-vault") {
			found = true
		}
	}
	if !found {
		t.Fatalf("explicit dot prefix did not find .secret-vault: %+v", gotDot)
	}
}
