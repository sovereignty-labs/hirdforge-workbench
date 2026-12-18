package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

var _ toolpkg.Tool = (*promoteToProjectTool)(nil)

// --- helpers --------------------------------------------------------------------

// promoteCall runs one handler directly (the routes are wired by server.go, not
// by this lane) and returns the recorder.
func promoteCall(t *testing.T, h http.HandlerFunc, method, target string, body any, pathVals map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = strings.NewReader(string(raw))
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, target, rdr)
	for k, v := range pathVals {
		req.SetPathValue(k, v)
	}
	w := httptest.NewRecorder()
	h(w, req)
	return w
}

func decodeBody[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return out
}

// promoteTestServer returns a server over a fresh data dir.
func promoteTestServer(t *testing.T) *Server {
	t.Helper()
	return newTestServerWith(t, nil).srv
}

// promoteTestRepo makes a committed git repo and skips when the platform temp
// dir itself sits under a path promotion refuses (e.g. TMPDIR under /run).
func promoteTestRepo(t *testing.T) string {
	t.Helper()
	repo := newCommittedRepo(t)
	if reason := promoteDenyReason(repo); reason != "" {
		t.Skipf("temp dir %s is %s: cannot exercise valid promote paths here", repo, reason)
	}
	return repo
}

func mustChat(t *testing.T, srv *Server, req createChatRequest) Thread {
	t.Helper()
	th, err := srv.createChat(context.Background(), req)
	if err != nil {
		t.Fatalf("createChat: %v", err)
	}
	return th
}

func mustOpenProject(t *testing.T, srv *Server, repo string) Project {
	t.Helper()
	p, err := srv.openProject(context.Background(), createProjectRequest{Path: repo, Name: "target"})
	if err != nil {
		t.Fatalf("openProject: %v", err)
	}
	return p
}

// addChatExchange records one finished user/assistant turn on a thread.
func addChatExchange(t *testing.T, srv *Server, threadID, user, assistant string) {
	t.Helper()
	turn, err := srv.store.CreateTurn(storepkg.Turn{ThreadID: threadID, AccessMode: modeStandard, State: "finished"})
	if err != nil {
		t.Fatalf("CreateTurn: %v", err)
	}
	for _, m := range []storepkg.Message{
		{ThreadID: threadID, TurnID: turn.ID, Role: "user", Text: user},
		{ThreadID: threadID, TurnID: turn.ID, Role: "assistant", Text: assistant},
	} {
		if _, err := srv.store.CreateMessage(m); err != nil {
			t.Fatalf("CreateMessage: %v", err)
		}
	}
}

func promoteEvents(srv *Server, kind, threadID string) []storepkg.Event {
	var out []storepkg.Event
	for _, e := range srv.store.ListEvents() {
		if e.Kind == kind && e.ThreadID != nil && *e.ThreadID == threadID {
			out = append(out, e)
		}
	}
	return out
}

func wantAPIErr[E error](t *testing.T, err error, what string) {
	t.Helper()
	var target E
	if err == nil {
		t.Fatalf("%s: want an error, got nil", what)
	}
	if !errors.As(err, &target) {
		t.Fatalf("%s: error %T %q is not the expected API error type", what, err, err)
	}
}

// --- chats -----------------------------------------------------------------------

func TestChatCreateAndListScratchIsolation(t *testing.T) {
	ts := newTestServerWith(t, nil)
	srv := ts.srv

	// Empty list is [] (never null), and no scratch project exists yet.
	w := promoteCall(t, srv.handleListChats, "GET", "/api/v1/chats", nil, nil)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("empty list = %d %q, want 200 []", w.Code, w.Body.String())
	}

	// Empty body is a valid create.
	w = promoteCall(t, srv.handleCreateChat, "POST", "/api/v1/chats", nil, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("create chat = %d %s", w.Code, w.Body.String())
	}
	a := decodeBody[Thread](t, w)
	w = promoteCall(t, srv.handleCreateChat, "POST", "/api/v1/chats", map[string]any{"title": "Second chat", "access_mode": "managed", "effort": "high", "model_override": "qwen"}, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("create chat 2 = %d %s", w.Code, w.Body.String())
	}
	b := decodeBody[Thread](t, w)

	if a.Kind != storepkg.ThreadKindChat || a.ProjectID != storepkg.ChatScratchProjectID {
		t.Fatalf("chat kind/project = %q/%q", a.Kind, a.ProjectID)
	}
	if a.Title != "New chat" || a.AccessMode != modeStandard || a.HarnessID != "native" {
		t.Fatalf("defaults: title=%q mode=%q harness=%q", a.Title, a.AccessMode, a.HarnessID)
	}
	if b.Title != "Second chat" || b.AccessMode != modeManaged || b.Effort == nil || *b.Effort != "high" || b.ModelOverride == nil || *b.ModelOverride != "qwen" {
		t.Fatalf("selectors not applied: %+v", b)
	}

	// Isolated per-thread scratch directories under <dataDir>/chat-scratch/<id>.
	for _, th := range []Thread{a, b} {
		want := filepath.Join(ts.dataDir, "chat-scratch", th.ID)
		if th.WorktreePath != want {
			t.Fatalf("worktree_path = %q, want %q", th.WorktreePath, want)
		}
		info, err := os.Stat(want)
		if err != nil || !info.IsDir() {
			t.Fatalf("scratch dir %s missing: %v", want, err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("scratch dir mode = %v, want 0700", info.Mode().Perm())
		}
		if th.WorkspaceStrategy != storepkg.WorkspaceStrategyRoot || th.WorkspaceOwnership != storepkg.WorkspaceOwnershipOwned {
			t.Fatalf("workspace = %q/%q", th.WorkspaceStrategy, th.WorkspaceOwnership)
		}
		if len(promoteEvents(srv, "chat.created", th.ID)) != 1 {
			t.Fatalf("chat.created event missing for %s", th.ID)
		}
	}
	if a.WorktreePath == b.WorktreePath {
		t.Fatal("two chats must not share a scratch dir")
	}

	// __chat__ stays out of the project list but resolves by id.
	if got := srv.store.ListProjects(); len(got) != 0 {
		t.Fatalf("ListProjects leaked the scratch project: %+v", got)
	}
	if _, ok := srv.store.GetProject(storepkg.ChatScratchProjectID); !ok {
		t.Fatal("scratch project must exist after a chat is created")
	}

	// Pinned chat sorts first.
	if err := srv.store.SetThreadPinned(a.ID, true); err != nil {
		t.Fatal(err)
	}
	c := mustChat(t, srv, createChatRequest{Title: "Third"})
	w = promoteCall(t, srv.handleListChats, "GET", "/api/v1/chats", nil, nil)
	list := decodeBody[[]Thread](t, w)
	if len(list) != 3 || list[0].ID != a.ID || !list[0].Pinned {
		t.Fatalf("pinned chat must sort first: %+v", list)
	}
	seen := map[string]bool{}
	for _, th := range list {
		seen[th.ID] = true
		if th.Kind != storepkg.ThreadKindChat {
			t.Fatalf("list returned a %q thread", th.Kind)
		}
	}
	if !seen[b.ID] || !seen[c.ID] {
		t.Fatalf("list missing chats: %+v", list)
	}
}

func TestChatCreateRejectsBadInputWithoutSideEffects(t *testing.T) {
	ts := newTestServerWith(t, nil)
	srv := ts.srv
	bad := []map[string]any{
		{"title": strings.Repeat("x", 500)},
		{"title": "two\nlines"},
		{"access_mode": "root"},
		{"endpoint_id": "ep_nope"},
		{"harness_id": "no-such-harness"},
		{"effort": "hi gh"},
		{"effort": strings.Repeat("e", 99)},
		{"model_override": "not-in-the-list"},
	}
	for _, body := range bad {
		w := promoteCall(t, srv.handleCreateChat, "POST", "/api/v1/chats", body, nil)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body %v = %d %s, want 400", body, w.Code, w.Body.String())
		}
	}
	w := promoteCall(t, srv.handleCreateChat, "POST", "/api/v1/chats", nil, nil)
	_ = w
	// Malformed JSON is a 400 too.
	req := httptest.NewRequest("POST", "/api/v1/chats", strings.NewReader("{nope"))
	rec := httptest.NewRecorder()
	srv.handleCreateChat(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON = %d, want 400", rec.Code)
	}

	// Only the one valid empty-body create left a thread and a directory.
	if got := srv.store.ListThreadsByKind(storepkg.ThreadKindChat); len(got) != 1 {
		t.Fatalf("rejected creates left %d chat threads, want exactly the 1 valid one", len(got))
	}
	entries, err := os.ReadDir(filepath.Join(ts.dataDir, "chat-scratch"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("scratch dir entries = %d (%v), want 1", len(entries), err)
	}
}

func TestListProjectArtifacts(t *testing.T) {
	srv := promoteTestServer(t)
	repo := promoteTestRepo(t)
	proj := mustOpenProject(t, srv, repo)
	ctx := context.Background()

	// Empty project: [] not null.
	w := promoteCall(t, srv.handleListProjectArtifacts, "GET", "/x", nil, map[string]string{"id": proj.ID})
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("empty = %d %q", w.Code, w.Body.String())
	}

	t1, err := srv.createThread(ctx, proj.ID, createThreadRequest{Title: "one"})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := srv.createThread(ctx, proj.ID, createThreadRequest{Title: "two"})
	if err != nil {
		t.Fatal(err)
	}
	for i, th := range []Thread{t1, t2} {
		if _, err := srv.store.CreateVisualArtifact(storepkg.VisualArtifact{
			ThreadID: th.ID, Title: []string{"alpha", "beta"}[i], Height: 100, ByteLength: 10, FilePath: "a.html",
		}); err != nil {
			t.Fatal(err)
		}
	}
	w = promoteCall(t, srv.handleListProjectArtifacts, "GET", "/x", nil, map[string]string{"id": proj.ID})
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d %s", w.Code, w.Body.String())
	}
	got := decodeBody[[]visualArtifactView](t, w)
	if len(got) != 2 {
		t.Fatalf("got %d artifacts, want 2 (one per thread): %+v", len(got), got)
	}
	threads := map[string]bool{}
	for _, a := range got {
		threads[a.ThreadID] = true
		if a.HTMLURL == "" {
			t.Errorf("artifact %s has no html_url", a.ID)
		}
	}
	if !threads[t1.ID] || !threads[t2.ID] {
		t.Fatalf("artifacts did not span both threads: %+v", got)
	}

	w = promoteCall(t, srv.handleListProjectArtifacts, "GET", "/x", nil, map[string]string{"id": "p_missing"})
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing project = %d, want 404", w.Code)
	}
}

// --- promote ---------------------------------------------------------------------

func TestPromoteThreadIntoExistingProject(t *testing.T) {
	srv := promoteTestServer(t)
	repo := promoteTestRepo(t)
	proj := mustOpenProject(t, srv, repo)
	chat := mustChat(t, srv, createChatRequest{Title: "Design notes", AccessMode: modeManaged, Effort: "high"})
	addChatExchange(t, srv, chat.ID, "How should we shard the queue?", "Shard by tenant id; keep ordering per tenant.")

	res, err := srv.promoteThread(context.Background(), chat.ID, promoteThreadRequest{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("promoteThread: %v", err)
	}
	if res.SourceThreadID != chat.ID || res.TargetProjectID != proj.ID || res.TargetProjectName != "target" {
		t.Fatalf("response ids: %+v", res)
	}
	if res.URLHash != "#thread/"+res.TargetThreadID || res.Thread.ID != res.TargetThreadID {
		t.Fatalf("url_hash/thread: %q %q", res.URLHash, res.Thread.ID)
	}
	if res.TargetTitle != "Design notes" {
		t.Fatalf("title = %q, want the source's", res.TargetTitle)
	}

	target, ok := srv.store.GetThread(res.TargetThreadID)
	if !ok {
		t.Fatal("target thread missing")
	}
	if target.Kind != storepkg.ThreadKindProject || target.ProjectID != proj.ID {
		t.Fatalf("kind/project = %q/%q", target.Kind, target.ProjectID)
	}
	if target.SourceThreadID == nil || *target.SourceThreadID != chat.ID {
		t.Fatalf("source_thread_id = %v", target.SourceThreadID)
	}
	if target.AccessMode != modeManaged || target.Effort == nil || *target.Effort != "high" {
		t.Fatalf("selectors not inherited: mode=%q effort=%v", target.AccessMode, target.Effort)
	}
	if target.WorktreePath == "" || target.Branch == "" {
		t.Fatalf("target must be a real worktree thread: %+v", target)
	}
	if st, err := os.Stat(target.WorktreePath); err != nil || !st.IsDir() {
		t.Fatalf("target worktree missing: %v", err)
	}
	if res.Branch != target.Branch {
		t.Fatalf("response branch %q != thread branch %q", res.Branch, target.Branch)
	}

	// The seed is one durable user message with the lineage header and the
	// auto-summarized conversation, under one finished turn.
	msgs := srv.store.ListMessages(target.ID)
	if len(msgs) != 1 || msgs[0].Role != "user" {
		t.Fatalf("seed messages = %+v", msgs)
	}
	for _, want := range []string{`Promoted from chat "Design notes"`, "How should we shard the queue?", "Shard by tenant id"} {
		if !strings.Contains(msgs[0].Text, want) {
			t.Errorf("seed message missing %q:\n%s", want, msgs[0].Text)
		}
	}
	if strings.Contains(msgs[0].Text, chat.ID) {
		t.Fatalf("seed message must not expose raw source thread id %q:\n%s", chat.ID, msgs[0].Text)
	}
	if res.Brief != msgs[0].Text {
		t.Error("response brief must equal the seeded message text")
	}
	turns := srv.store.ListTurns(target.ID)
	if len(turns) != 1 || turns[0].State != "finished" || turns[0].ID != msgs[0].TurnID || turns[0].FinishedAt == nil {
		t.Fatalf("seed turn = %+v", turns)
	}

	// Events on both threads, durable; the source is left alone.
	for _, id := range []string{chat.ID, target.ID} {
		evs := promoteEvents(srv, "thread.promoted", id)
		if len(evs) != 1 {
			t.Fatalf("thread.promoted on %s: %d events", id, len(evs))
		}
		var p map[string]any
		if err := json.Unmarshal(evs[0].Payload, &p); err != nil {
			t.Fatal(err)
		}
		if p["source_thread_id"] != chat.ID || p["target_thread_id"] != target.ID || p["target_project_id"] != proj.ID || p["url_hash"] != res.URLHash {
			t.Fatalf("event payload on %s: %v", id, p)
		}
	}
	src, _ := srv.store.GetThread(chat.ID)
	if src.Kind != storepkg.ThreadKindChat || src.ArchivedAt != nil || len(srv.store.ListMessages(chat.ID)) != 2 {
		t.Fatalf("source thread was modified: %+v", src)
	}
	if len(srv.store.ListThreadsByKind(storepkg.ThreadKindChat)) != 1 {
		t.Fatal("promotion must not remove the chat from the chat list")
	}
}

func TestPromoteThreadExplicitBriefTitleBranchAndCaps(t *testing.T) {
	srv := promoteTestServer(t)
	repo := promoteTestRepo(t)
	proj := mustOpenProject(t, srv, repo)
	chat := mustChat(t, srv, createChatRequest{})
	ctx := context.Background()

	res, err := srv.promoteThread(ctx, chat.ID, promoteThreadRequest{
		ProjectID: proj.ID, Title: "Implement sharding", Branch: "feat/shard", Brief: "  Build the sharder.  ",
	})
	if err != nil {
		t.Fatalf("promoteThread: %v", err)
	}
	if res.TargetTitle != "Implement sharding" || res.Branch != "feat/shard" {
		t.Fatalf("title/branch = %q/%q", res.TargetTitle, res.Branch)
	}
	if !strings.HasSuffix(res.Brief, "\n\nBuild the sharder.") || !strings.HasPrefix(res.Brief, promoteLineage(chat)+"\n\n") || strings.Contains(res.Brief, chat.ID) {
		t.Fatalf("brief = %q", res.Brief)
	}
	if got := gitOut(t, res.Thread.WorktreePath, "rev-parse", "--abbrev-ref", "HEAD"); strings.TrimSpace(got) != "feat/shard" {
		t.Fatalf("worktree branch = %q", got)
	}

	// An oversized explicit brief is capped LOUDLY: marker in the text, flag on the event.
	big := strings.Repeat("é", promoteBriefMax) // 2 bytes each: well over the cap
	res2, err := srv.promoteThread(ctx, chat.ID, promoteThreadRequest{ProjectID: proj.ID, Brief: big})
	if err != nil {
		t.Fatalf("promoteThread big: %v", err)
	}
	body := strings.TrimPrefix(res2.Brief, promoteLineage(chat)+"\n\n")
	if len(body) > promoteBriefMax+len(promoteTruncatedMarker) || !strings.HasSuffix(body, promoteTruncatedMarker) {
		t.Fatalf("brief not capped with a marker: len=%d", len(body))
	}
	if !strings.HasPrefix(body, "é") || strings.ContainsRune(body, '\uFFFD') {
		t.Fatal("brief was cut mid-rune")
	}
	evs := promoteEvents(srv, "thread.promoted", res2.TargetThreadID)
	if len(evs) != 1 || !strings.Contains(string(evs[0].Payload), `"brief_truncated":true`) {
		t.Fatalf("truncation must be flagged on the event: %v", evs)
	}
}

func TestPromoteLineageUsesHumanTitleOnly(t *testing.T) {
	if got := promoteLineage(Thread{ID: "t_1_abc", Title: "Design notes"}); got != `Promoted from chat "Design notes"` {
		t.Fatalf("named title lineage = %q", got)
	}
	for _, src := range []Thread{
		{ID: "t_1_abc", Title: ""},
		{ID: "t_1_abc", Title: "thread t_1_abc"},
	} {
		got := promoteLineage(src)
		if got != "Promoted from standalone chat" || strings.Contains(got, src.ID) {
			t.Fatalf("fallback lineage for %+v = %q", src, got)
		}
	}
}

func TestPromoteThreadRefusalsLeaveNoTrace(t *testing.T) {
	srv := promoteTestServer(t)
	repo := promoteTestRepo(t)
	proj := mustOpenProject(t, srv, repo)
	chat := mustChat(t, srv, createChatRequest{})
	ctx := context.Background()
	before := len(srv.store.ListThreads(proj.ID))

	cases := []struct {
		name string
		src  string
		req  promoteThreadRequest
	}{
		{"missing source", "t_nope", promoteThreadRequest{ProjectID: proj.ID}},
		{"no target", chat.ID, promoteThreadRequest{}},
		{"scratch project target", chat.ID, promoteThreadRequest{ProjectID: storepkg.ChatScratchProjectID}},
		{"unknown project", chat.ID, promoteThreadRequest{ProjectID: "p_nope"}},
		{"bad branch", chat.ID, promoteThreadRequest{ProjectID: proj.ID, Branch: "-rf"}},
		{"bad title", chat.ID, promoteThreadRequest{ProjectID: proj.ID, Title: "a\nb"}},
		{"branch vs root strategy", chat.ID, promoteThreadRequest{ProjectID: proj.ID, Branch: "x", WorkspaceStrategy: &WorkspaceStrategy{Type: "root"}}},
		{"denied path", chat.ID, promoteThreadRequest{ProjectPath: "/etc", CreateProject: true}},
		{"path without create_project and no open project", chat.ID, promoteThreadRequest{ProjectPath: t.TempDir()}},
	}
	for _, tc := range cases {
		if _, err := srv.promoteThread(ctx, tc.src, tc.req); err == nil {
			t.Errorf("%s: want an error", tc.name)
		}
	}
	if got := len(srv.store.ListThreads(proj.ID)); got != before {
		t.Fatalf("refused promotions created %d threads", got-before)
	}
	if got := len(srv.store.ListProjects()); got != 1 {
		t.Fatalf("refused promotions registered projects: %d", got)
	}
	if n := len(srv.store.ListThreadsByKind(storepkg.ThreadKindProject)); n != before {
		t.Fatalf("project-kind threads = %d", n)
	}

	// Archived source / archived target project are 409s.
	if err := srv.store.ArchiveThread(chat.ID); err != nil {
		t.Fatal(err)
	}
	_, err := srv.promoteThread(ctx, chat.ID, promoteThreadRequest{ProjectID: proj.ID})
	wantAPIErr[errConflict](t, err, "archived source")
	if err := srv.store.UnarchiveThread(chat.ID); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.ArchiveProject(proj.ID); err != nil {
		t.Fatal(err)
	}
	_, err = srv.promoteThread(ctx, chat.ID, promoteThreadRequest{ProjectID: proj.ID})
	wantAPIErr[errConflict](t, err, "archived project")
}

func TestPromoteThreadStartTurnFailureRollsBack(t *testing.T) {
	// The test server has no inference endpoint, so the first turn cannot
	// start: the whole promotion must unwind, loudly.
	srv := promoteTestServer(t)
	repo := promoteTestRepo(t)
	proj := mustOpenProject(t, srv, repo)
	chat := mustChat(t, srv, createChatRequest{})

	_, err := srv.promoteThread(context.Background(), chat.ID, promoteThreadRequest{ProjectID: proj.ID, StartTurn: true})
	if err == nil {
		t.Fatal("start_turn without an endpoint must fail")
	}
	if got := srv.store.ListThreads(proj.ID); len(got) != 0 {
		t.Fatalf("failed promotion left threads behind: %+v", got)
	}
	if evs := promoteEvents(srv, "thread.promote_failed", chat.ID); len(evs) != 1 {
		t.Fatalf("thread.promote_failed events = %d, want 1", len(evs))
	}
	if evs := promoteEvents(srv, "thread.promoted", chat.ID); len(evs) != 0 {
		t.Fatal("a failed promotion must not emit thread.promoted")
	}
	if entries, _ := os.ReadDir(filepath.Join(srv.dataDir, "worktrees", proj.ID)); len(entries) != 0 {
		t.Fatalf("worktree directory left behind: %v", entries)
	}
}

func TestPromoteThreadProjectPathCreateProject(t *testing.T) {
	srv := promoteTestServer(t)
	repo := promoteTestRepo(t)
	chat := mustChat(t, srv, createChatRequest{Title: "Spike"})
	ctx := context.Background()
	resolved, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}

	// Without create_project and no open project at the path: refused, nothing registered.
	_, err = srv.promoteThread(ctx, chat.ID, promoteThreadRequest{ProjectPath: repo})
	wantAPIErr[errNotFound](t, err, "unregistered path without create_project")
	if len(srv.store.ListProjects()) != 0 {
		t.Fatal("a refused promotion registered a project")
	}

	res, err := srv.promoteThread(ctx, chat.ID, promoteThreadRequest{ProjectPath: repo, CreateProject: true, ProjectName: "Spike repo"})
	if err != nil {
		t.Fatalf("promoteThread: %v", err)
	}
	projects := srv.store.ListProjects()
	if len(projects) != 1 || projects[0].Path != resolved || projects[0].Name != "Spike repo" || !projects[0].IsGitRepo {
		t.Fatalf("projects = %+v", projects)
	}
	if res.TargetProjectID != projects[0].ID || res.TargetProjectName != "Spike repo" {
		t.Fatalf("response project = %q/%q", res.TargetProjectID, res.TargetProjectName)
	}
	target, _ := srv.store.GetThread(res.TargetThreadID)
	if target.Kind != storepkg.ThreadKindProject || target.WorktreePath == "" {
		t.Fatalf("target = %+v", target)
	}

	// A second promotion at the same path reuses the project (no duplicate).
	res2, err := srv.promoteThread(ctx, chat.ID, promoteThreadRequest{ProjectPath: repo, CreateProject: true})
	if err != nil {
		t.Fatalf("second promote: %v", err)
	}
	if res2.TargetProjectID != projects[0].ID || len(srv.store.ListProjects()) != 1 {
		t.Fatal("second promotion must reuse the registered project")
	}
}

func TestPromoteThreadNonGitPathNeverInitializesGit(t *testing.T) {
	srv := promoteTestServer(t)
	chat := mustChat(t, srv, createChatRequest{})
	dir := t.TempDir()
	if reason := promoteDenyReason(dir); reason != "" {
		t.Skipf("temp dir is %s", reason)
	}
	_, err := srv.promoteThread(context.Background(), chat.ID, promoteThreadRequest{ProjectPath: dir, CreateProject: true})
	wantAPIErr[errConflict](t, err, "non-git path")
	if !strings.Contains(err.Error(), "not a git repository") {
		t.Fatalf("error should explain the git-init choice: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(dir, ".git")); serr == nil {
		t.Fatal("promotion ran git init behind the operator's back")
	}
	if len(srv.store.ListProjects()) != 0 {
		t.Fatal("a non-git path must not be registered")
	}
	// An already-open read-only project is refused too: a promoted thread needs a worktree.
	decl := true
	p, err := srv.openProject(context.Background(), createProjectRequest{Path: dir, GitInitDeclined: &decl})
	if err != nil {
		t.Fatal(err)
	}
	_, err = srv.promoteThread(context.Background(), chat.ID, promoteThreadRequest{ProjectID: p.ID})
	wantAPIErr[errConflict](t, err, "read-only project target")
}

func TestPromoteThreadHTTPHandler(t *testing.T) {
	srv := promoteTestServer(t)
	repo := promoteTestRepo(t)
	proj := mustOpenProject(t, srv, repo)
	chat := mustChat(t, srv, createChatRequest{})

	w := promoteCall(t, srv.handlePromoteThread, "POST", "/x", map[string]any{"project_id": proj.ID, "brief": "go"}, map[string]string{"id": chat.ID})
	if w.Code != http.StatusCreated {
		t.Fatalf("promote = %d %s", w.Code, w.Body.String())
	}
	res := decodeBody[promoteThreadResponse](t, w)
	if res.SourceThreadID != chat.ID || !strings.HasPrefix(res.URLHash, "#thread/") || res.Thread.Kind != storepkg.ThreadKindProject {
		t.Fatalf("response = %+v", res)
	}
	if w := promoteCall(t, srv.handlePromoteThread, "POST", "/x", map[string]any{"project_id": proj.ID}, map[string]string{"id": "t_nope"}); w.Code != http.StatusNotFound {
		t.Fatalf("missing source = %d, want 404", w.Code)
	}
	if w := promoteCall(t, srv.handlePromoteThread, "POST", "/x", map[string]any{}, map[string]string{"id": chat.ID}); w.Code != http.StatusBadRequest {
		t.Fatalf("no target = %d, want 400", w.Code)
	}
	if w := promoteCall(t, srv.handlePromoteThread, "POST", "/x", map[string]any{"project_path": "/etc", "create_project": true}, map[string]string{"id": chat.ID}); w.Code != http.StatusForbidden {
		t.Fatalf("denied path = %d, want 403", w.Code)
	}
	req := httptest.NewRequest("POST", "/x", strings.NewReader("{nope"))
	req.SetPathValue("id", chat.ID)
	rec := httptest.NewRecorder()
	srv.handlePromoteThread(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed body = %d, want 400", rec.Code)
	}
}

// --- path confinement ------------------------------------------------------------

func TestPromotePathConfinement(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(promoteRootsEnv, "")
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "worktrees", "p1"), 0o700); err != nil {
		t.Fatal(err)
	}
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(filepath.Join(sshDir, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	okProject := filepath.Join(home, "code", "proj")
	if err := os.MkdirAll(okProject, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, "code", "afile")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	links := t.TempDir()
	mustSymlink := func(target, name string) string {
		p := filepath.Join(links, name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	linkToData := mustSymlink(dataDir, "to-data")
	linkIntoData := mustSymlink(filepath.Join(dataDir, "worktrees", "p1"), "into-data")
	linkToEtc := mustSymlink("/etc", "to-etc")
	linkToSSH := mustSymlink(sshDir, "to-ssh")
	broken := mustSymlink(filepath.Join(links, "does-not-exist"), "broken")
	okLink := mustSymlink(okProject, "to-proj")

	reject := []struct {
		name string
		path string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"relative", "code/proj"},
		{"dot relative", "./code/proj"},
		{"NUL byte", okProject + "\x00/etc"},
		{"dotdot", okProject + "/../proj"},
		{"trailing slash", okProject + "/"},
		{"doubled slash", home + "//code/proj"},
		{"nonexistent", filepath.Join(home, "nope")},
		{"regular file", file},
		{"broken symlink", broken},
		{"dataDir", dataDir},
		{"dataDir subdir", filepath.Join(dataDir, "worktrees")},
		{"dataDir deep subdir", filepath.Join(dataDir, "worktrees", "p1")},
		{"dataDir parent", filepath.Dir(dataDir)},
		{"symlink to dataDir", linkToData},
		{"symlink into dataDir", linkIntoData},
		{"symlink to /etc", linkToEtc},
		{"symlink to ~/.ssh", linkToSSH},
		{"/etc", "/etc"},
		{"/etc subdir", "/etc/ssh"},
		{"/proc", "/proc"},
		{"/sys", "/sys"},
		{"/dev", "/dev"},
		{"/boot", "/boot"},
		{"/root", "/root"},
		{"/run", "/run"},
		{"/var/run", "/var/run"},
		{"~/.ssh", sshDir},
		{"~/.ssh subdir", filepath.Join(sshDir, "keys")},
		{"filesystem root", "/"},
		{"bare $HOME", home},
		{"parent of $HOME", filepath.Dir(home)},
	}
	for _, tc := range reject {
		got, err := validatePromoteProjectPath(tc.path, dataDir)
		if err == nil {
			t.Errorf("%s (%q): accepted as %q, want rejection", tc.name, tc.path, got)
		}
	}

	// Typed errors: confinement is a 403, shape is a 400, missing is a 404.
	_, err := validatePromoteProjectPath("/etc", dataDir)
	wantAPIErr[errForbidden](t, err, "/etc")
	_, err = validatePromoteProjectPath("rel", dataDir)
	wantAPIErr[errInvalid](t, err, "relative")
	_, err = validatePromoteProjectPath(filepath.Join(home, "nope"), dataDir)
	wantAPIErr[errNotFound](t, err, "nonexistent")

	// Workbench's own state names are refused wherever they appear.
	for _, name := range []string{"sealed-keychain", "workbench-auth", "workbench-tls", "state.sqlite"} {
		d := filepath.Join(home, "code", name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := validatePromoteProjectPath(d, dataDir); err == nil {
			t.Errorf("path containing %q accepted", name)
		}
	}
	for _, name := range []string{".gnupg", ".aws", ".kube"} {
		d := filepath.Join(home, "code", name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := validatePromoteProjectPath(d, dataDir); err == nil {
			t.Errorf("path containing %q accepted", name)
		}
	}

	// A specific project directory is fine; a symlink to one resolves to it.
	wantResolved, _ := filepath.EvalSymlinks(okProject)
	for _, p := range []string{okProject, okLink} {
		got, err := validatePromoteProjectPath(p, dataDir)
		if err != nil || got != wantResolved {
			t.Errorf("valid path %q = %q, %v; want %q", p, got, err, wantResolved)
		}
	}
	// A look-alike component is not the denied one.
	lookalike := filepath.Join(home, "code", "my.sshfoo")
	if err := os.MkdirAll(lookalike, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := validatePromoteProjectPath(lookalike, dataDir); err != nil {
		t.Errorf("look-alike component rejected: %v", err)
	}

	// Nothing was written by validation.
	if entries, _ := os.ReadDir(dataDir); len(entries) != 1 {
		t.Errorf("validation wrote into the data dir: %v", entries)
	}
}

func TestPromotePathAllowlist(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dataDir := t.TempDir()
	allowed := filepath.Join(home, "work")
	other := filepath.Join(home, "elsewhere")
	for _, d := range []string{filepath.Join(allowed, "a"), other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	linkOut := filepath.Join(allowed, "escape")
	if err := os.Symlink(other, linkOut); err != nil {
		t.Fatal(err)
	}

	// Unset: any non-denied path passes.
	t.Setenv(promoteRootsEnv, "")
	if _, err := validatePromoteProjectPath(other, dataDir); err != nil {
		t.Fatalf("no allowlist: %v", err)
	}

	t.Setenv(promoteRootsEnv, allowed+":"+filepath.Join(home, "nonexistent-root"))
	if _, err := validatePromoteProjectPath(filepath.Join(allowed, "a"), dataDir); err != nil {
		t.Errorf("inside an allowed root rejected: %v", err)
	}
	if _, err := validatePromoteProjectPath(other, dataDir); err == nil {
		t.Error("outside the allowlist accepted")
	}
	// A symlink inside the root that escapes it is judged by where it lands.
	if _, err := validatePromoteProjectPath(linkOut, dataDir); err == nil {
		t.Error("symlink escaping the allowed root accepted")
	}
	// An allowlist of only unusable entries fails closed.
	t.Setenv(promoteRootsEnv, "relative/root: :")
	if _, err := validatePromoteProjectPath(filepath.Join(allowed, "a"), dataDir); err == nil {
		t.Error("allowlist with no usable root must fail closed")
	}
	// The allowlist never widens the deny rules.
	t.Setenv(promoteRootsEnv, "/etc:"+home)
	if _, err := validatePromoteProjectPath("/etc", dataDir); err == nil {
		t.Error("allowlist widened the deny list")
	}
}

// --- policy ----------------------------------------------------------------------

func TestPromoteClassify(t *testing.T) {
	type c struct {
		name string
		mode string
		args map[string]any
		tier string
		rule string
	}
	cases := []c{
		{"path unmanaged", modeUnmanaged, map[string]any{"project_path": "/home/x/p"}, tierHeld, rulePromotePath},
		{"path standard", modeStandard, map[string]any{"project_path": "/home/x/p"}, tierHeld, rulePromotePath},
		{"path managed", modeManaged, map[string]any{"project_path": "/home/x/p"}, tierHeld, rulePromotePath},
		{"camel path unmanaged", modeUnmanaged, map[string]any{"projectPath": "/home/x/p"}, tierHeld, rulePromotePath},
		{"create unmanaged", modeUnmanaged, map[string]any{"create_project": true}, tierHeld, rulePromotePath},
		{"camel create unmanaged", modeUnmanaged, map[string]any{"createProject": true}, tierHeld, rulePromotePath},
		{"string create unmanaged", modeUnmanaged, map[string]any{"create_project": "true"}, tierHeld, rulePromotePath},
		{"path plus id unmanaged", modeUnmanaged, map[string]any{"project_id": "p1", "project_path": "/x/y"}, tierHeld, rulePromotePath},
		{"id standard", modeStandard, map[string]any{"project_id": "p1"}, tierHeld, rulePromote},
		{"id managed", modeManaged, map[string]any{"project_id": "p1"}, tierHeld, rulePromote},
		{"id unmanaged", modeUnmanaged, map[string]any{"project_id": "p1"}, tierFree, rulePromoteUnmanaged},
		{"id plus brief unmanaged", modeUnmanaged, map[string]any{"project_id": "p1", "brief": "x", "create_project": false}, tierFree, rulePromoteUnmanaged},
		{"unknown mode fails closed", "weird", map[string]any{"project_id": "p1"}, tierHeld, rulePromote},
		{"no args standard", modeStandard, nil, tierHeld, rulePromote},
	}
	for _, tc := range cases {
		tier, rule, reason := classifyPromoteToProject(tc.mode, tc.args)
		if tier != tc.tier || rule != tc.rule || reason == "" {
			t.Errorf("%s: got (%q, %q, %q), want tier=%q rule=%q", tc.name, tier, rule, reason, tc.tier, tc.rule)
		}
	}
	if rulePromotePath != "thread.promote.path" || rulePromote != "thread.promote" || rulePromoteUnmanaged != "thread.promote.unmanaged" {
		t.Fatal("rule ids are the audit trail: they must not drift")
	}
}

// --- tool ------------------------------------------------------------------------

func TestPromoteToProjectToolExecute(t *testing.T) {
	srv := promoteTestServer(t)
	repo := promoteTestRepo(t)
	proj := mustOpenProject(t, srv, repo)
	chat := mustChat(t, srv, createChatRequest{Title: "Tool chat"})
	addChatExchange(t, srv, chat.ID, "plan the migration", "three steps")
	tool := &promoteToProjectTool{server: srv, threadID: chat.ID, ctx: context.Background()}

	if tool.Name() != promoteToProjectToolName || promoteToProjectToolName != "promote_to_project" {
		t.Fatalf("tool name = %q", tool.Name())
	}
	for _, k := range []string{"project_id", "project_path", "project_name", "create_project", "title", "brief", "branch", "start_turn"} {
		if _, ok := tool.Parameters()[k]; !ok {
			t.Errorf("parameter %q not declared", k)
		}
	}

	res := tool.Execute(map[string]interface{}{"project_id": proj.ID, "title": "Migration", "brief": "Do the migration."})
	if res.Error != "" {
		t.Fatalf("Execute error: %s", res.Error)
	}
	var out promoteThreadResponse
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("output is not the handoff JSON: %v\n%s", err, res.Output)
	}
	if out.SourceThreadID != chat.ID || out.TargetProjectID != proj.ID || out.TargetTitle != "Migration" {
		t.Fatalf("handoff = %+v", out)
	}
	if out.URLHash != "#thread/"+out.TargetThreadID || out.Thread.ID != out.TargetThreadID {
		t.Fatalf("url_hash/thread = %q / %q", out.URLHash, out.Thread.ID)
	}
	if strings.Contains(res.Output, "\n  ") {
		t.Error("handoff payload should be compact JSON")
	}
	target, ok := srv.store.GetThread(out.TargetThreadID)
	if !ok || target.Kind != storepkg.ThreadKindProject || target.SourceThreadID == nil || *target.SourceThreadID != chat.ID {
		t.Fatalf("target = %+v", target)
	}

	// camelCase aliases are honored.
	if res := tool.Execute(map[string]interface{}{"projectId": proj.ID}); res.Error != "" {
		t.Fatalf("camelCase projectId: %s", res.Error)
	}

	// Path escapes are refused by the tool itself (policy holding is a separate layer).
	before := len(srv.store.ListProjects())
	for _, args := range []map[string]interface{}{
		{"project_path": "/etc", "create_project": true},
		{"project_path": srv.dataDir, "create_project": true},
		{"project_path": "relative", "create_project": true},
		{},
	} {
		if res := tool.Execute(args); res.Error == "" {
			t.Errorf("args %v: want an error", args)
		}
	}
	if len(srv.store.ListProjects()) != before {
		t.Fatal("a refused tool call registered a project")
	}
	// The tool promotes only its own thread: a bogus caller id is a not-found.
	bad := &promoteToProjectTool{server: srv, threadID: "t_nope"}
	if res := bad.Execute(map[string]interface{}{"project_id": proj.ID}); res.Error == "" {
		t.Fatal("unknown caller thread must fail")
	}
}

// --- end to end through the real Handler() ------------------------------------

// e2eDo issues one request against the server's real mux (routes as wired by
// newHandler, not the handlers called directly) and returns the recorder.
func e2eDo(t *testing.T, srv *Server, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = strings.NewReader(string(raw))
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, target, rdr)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// TestChatPromoteArtifactsDeleteEndToEnd: create a chat, list it, pin it,
// promote it into a project, list that project's artifacts, then delete the
// chat — the delete must remove the plain (non-git) scratch folder instead of
// failing on `git rev-parse`.
func TestChatPromoteArtifactsDeleteEndToEnd(t *testing.T) {
	ts := newTestServerWith(t, nil)
	srv := ts.srv
	repo := promoteTestRepo(t)
	proj := mustOpenProject(t, srv, repo)

	w := e2eDo(t, srv, "POST", "/api/v1/chats", map[string]any{"title": "Sketchpad"})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST /chats = %d %s", w.Code, w.Body.String())
	}
	chat := decodeBody[Thread](t, w)
	if chat.Kind != storepkg.ThreadKindChat || chat.Pinned {
		t.Fatalf("created chat = %+v", chat)
	}
	scratch := filepath.Join(ts.dataDir, "chat-scratch", chat.ID)
	if chat.WorktreePath != scratch {
		t.Fatalf("worktree_path = %q, want %q", chat.WorktreePath, scratch)
	}
	if err := os.WriteFile(filepath.Join(scratch, "note.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}

	w = e2eDo(t, srv, "GET", "/api/v1/chats", nil)
	if list := decodeBody[[]Thread](t, w); w.Code != http.StatusOK || len(list) != 1 || list[0].ID != chat.ID {
		t.Fatalf("GET /chats = %d %s", w.Code, w.Body.String())
	}

	// Pin through PATCH: persisted, announced as thread.updated, and the
	// pinned flag survives a re-read.
	w = e2eDo(t, srv, "PATCH", "/api/v1/threads/"+chat.ID, map[string]any{"pinned": true})
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH pinned = %d %s", w.Code, w.Body.String())
	}
	if got := decodeBody[Thread](t, w); !got.Pinned {
		t.Fatalf("PATCH response not pinned: %+v", got)
	}
	if st, _ := srv.store.GetThread(chat.ID); !st.Pinned {
		t.Fatal("pinned was not persisted")
	}
	if evs := promoteEvents(srv, "thread.updated", chat.ID); len(evs) != 1 {
		t.Fatalf("thread.updated events = %d, want 1", len(evs))
	}
	// A PATCH that does not mention pinned leaves it alone.
	if w = e2eDo(t, srv, "PATCH", "/api/v1/threads/"+chat.ID, map[string]any{"effort": "high"}); w.Code != http.StatusOK {
		t.Fatalf("PATCH effort = %d %s", w.Code, w.Body.String())
	}
	if st, _ := srv.store.GetThread(chat.ID); !st.Pinned {
		t.Fatal("an unrelated PATCH cleared pinned")
	}
	if evs := promoteEvents(srv, "thread.updated", chat.ID); len(evs) != 1 {
		t.Fatalf("an unrelated PATCH emitted thread.updated (%d events)", len(evs))
	}

	// Promote through the route.
	addChatExchange(t, srv, chat.ID, "Plan the cache", "Use an LRU.")
	w = e2eDo(t, srv, "POST", "/api/v1/threads/"+chat.ID+"/promote", map[string]any{"project_id": proj.ID})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST promote = %d %s", w.Code, w.Body.String())
	}
	res := decodeBody[promoteThreadResponse](t, w)
	if res.TargetProjectID != proj.ID || res.Thread.Kind != storepkg.ThreadKindProject {
		t.Fatalf("promote response = %+v", res)
	}

	// The project artifacts list (empty here, but routed and shaped).
	w = e2eDo(t, srv, "GET", "/api/v1/projects/"+proj.ID+"/artifacts", nil)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("GET artifacts = %d %q", w.Code, w.Body.String())
	}
	if _, err := srv.store.CreateVisualArtifact(storepkg.VisualArtifact{
		ThreadID: res.TargetThreadID, Title: "plan", Height: 100, ByteLength: 10, FilePath: "a.html",
	}); err != nil {
		t.Fatal(err)
	}
	w = e2eDo(t, srv, "GET", "/api/v1/projects/"+proj.ID+"/artifacts", nil)
	if arts := decodeBody[[]visualArtifactView](t, w); w.Code != http.StatusOK || len(arts) != 1 || arts[0].ThreadID != res.TargetThreadID {
		t.Fatalf("GET artifacts after create = %d %s", w.Code, w.Body.String())
	}

	// Delete the chat: 204, the scratch directory and the row are gone, and
	// the promoted project thread (a different thread) is untouched.
	w = e2eDo(t, srv, "DELETE", "/api/v1/threads/"+chat.ID, nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE chat = %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("scratch dir survived the delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ts.dataDir, "chat-scratch")); err != nil {
		t.Fatalf("the scratch ROOT must survive a chat delete: %v", err)
	}
	if _, ok := srv.store.GetThread(chat.ID); ok {
		t.Fatal("chat row survived the delete")
	}
	if _, ok := srv.store.GetThread(res.TargetThreadID); !ok {
		t.Fatal("deleting the chat removed the promoted thread")
	}
	if evs := promoteEvents(srv, "thread.deleted", chat.ID); len(evs) != 1 {
		t.Fatalf("thread.deleted events = %d", len(evs))
	}
}

// TestScratchDirOfConfinement: only a path strictly inside chat-scratch is a
// removable scratch dir (tomte-scratch is owned by the tomte, never removed
// through thread delete); the roots, escapes, relatives, and
// every other location are not (absence-of-side-effect: delete never reaches
// outside the scratch subtrees).
func TestScratchDirOfConfinement(t *testing.T) {
	srv := promoteTestServer(t)
	d := srv.dataDir
	yes := []string{
		filepath.Join(d, "chat-scratch", "t_1"),
		filepath.Join(d, "chat-scratch", "t_1", "..", "t_2"),
	}
	for _, p := range yes {
		if _, ok := srv.chatScratchDirOf(p); !ok {
			t.Errorf("scratchDirOf(%q) = false, want true", p)
		}
	}
	no := []string{
		"",
		"chat-scratch/t_1",
		filepath.Join(d, "chat-scratch"),
		filepath.Join(d, "tomte-scratch"),
		filepath.Join(d, "tomte-scratch", "tomte_1"),
		filepath.Join(d, "chat-scratch", ".."),
		filepath.Join(d, "chat-scratch", "t_1", "..", ".."),
		filepath.Join(d, "chat-scratchy", "t_1"),
		filepath.Join(d, "worktrees", "t_1"),
		d,
		"/",
		"/tmp",
	}
	for _, p := range no {
		if got, ok := srv.chatScratchDirOf(p); ok {
			t.Errorf("scratchDirOf(%q) = %q, true; want false", p, got)
		}
	}
}

// TestDeleteThreadKeepsExternalWorkspaceUntouched: a thread whose worktree is
// an externally-owned (root) directory outside the scratch subtrees is never
// removed by a thread delete — the scratch branch must not widen that.
func TestDeleteThreadKeepsExternalWorkspaceUntouched(t *testing.T) {
	srv := promoteTestServer(t)
	repo := promoteTestRepo(t)
	proj := mustOpenProject(t, srv, repo)
	th, err := srv.createThread(context.Background(), proj.ID, createThreadRequest{Title: "root", WorkspaceStrategy: &WorkspaceStrategy{Type: "root"}})
	if err != nil {
		t.Skipf("root-strategy thread unavailable here: %v", err)
	}
	if err := srv.deleteThread(context.Background(), th.ID); err != nil {
		t.Fatalf("deleteThread: %v", err)
	}
	if _, err := os.Stat(repo); err != nil {
		t.Fatalf("deleting a root-workspace thread removed the project dir: %v", err)
	}
}

// TestAutoTitleChatPlaceholder: a chat's "New chat" placeholder auto-titles
// from the first prompt; an operator-chosen title is never replaced, and a
// non-chat thread titled "New chat" is left alone.
func TestAutoTitleChatPlaceholder(t *testing.T) {
	srv := promoteTestServer(t)
	repo := promoteTestRepo(t)
	proj := mustOpenProject(t, srv, repo)

	chat := mustChat(t, srv, createChatRequest{})
	srv.autoTitleThread(chat.ID, "How do I shard the queue by tenant?")
	if got, _ := srv.store.GetThread(chat.ID); got.Title != "How do I shard the queue by tenant?" {
		t.Fatalf("chat title = %q, want derived from the prompt", got.Title)
	}
	if evs := promoteEvents(srv, "thread.renamed", chat.ID); len(evs) != 1 {
		t.Fatalf("thread.renamed events = %d, want 1", len(evs))
	}

	named := mustChat(t, srv, createChatRequest{Title: "Mine"})
	srv.autoTitleThread(named.ID, "something else entirely")
	if got, _ := srv.store.GetThread(named.ID); got.Title != "Mine" {
		t.Fatalf("operator title replaced: %q", got.Title)
	}

	pt, err := srv.createThread(context.Background(), proj.ID, createThreadRequest{Title: "New chat"})
	if err != nil {
		t.Fatal(err)
	}
	srv.autoTitleThread(pt.ID, "a prompt")
	if got, _ := srv.store.GetThread(pt.ID); got.Title != "New chat" {
		t.Fatalf("project thread titled %q was auto-renamed to %q", "New chat", got.Title)
	}
}

// TestPromoteToProjectToolRegistration: promote_to_project is a depth-0 tool
// only (a child session cannot promote), and the policy dispatch reaches
// classifyPromoteToProject.
func TestPromoteToProjectToolRegistration(t *testing.T) {
	srv := promoteTestServer(t)
	has := func(names []string) bool {
		for _, n := range names {
			if n == promoteToProjectToolName {
				return true
			}
		}
		return false
	}
	if !has(srv.builtinWorkbenchToolNames(false)) {
		t.Error("promote_to_project missing from the depth-0 tool set")
	}
	if has(srv.builtinWorkbenchToolNames(true)) {
		t.Error("promote_to_project leaked into the child tool set")
	}
	if tier, rule, _ := classifyFull(modeManaged, promoteToProjectToolName, map[string]any{"project_id": "p_1"}, "/w", "", nil, false); tier != tierHeld || rule != rulePromote {
		t.Errorf("managed promote by id = %s/%s, want held/%s", tier, rule, rulePromote)
	}
	if tier, rule, _ := classifyFull(modeUnmanaged, promoteToProjectToolName, map[string]any{"project_id": "p_1"}, "/w", "", nil, false); tier != tierFree || rule != rulePromoteUnmanaged {
		t.Errorf("unmanaged promote by id = %s/%s, want free/%s", tier, rule, rulePromoteUnmanaged)
	}
}

// --- Wave 4 audit hardening (lane 5A) -----------------------------------------

func TestForkChatThreadStaysAVisibleChatWithOwnScratch(t *testing.T) {
	srv := promoteTestServer(t)
	chat := mustChat(t, srv, createChatRequest{Title: "src"})
	addChatExchange(t, srv, chat.ID, "hello", "world")

	res, err := srv.forkThread(context.Background(), "", chat.ID, forkThreadRequest{Title: "forked"})
	if err != nil {
		t.Fatalf("forkThread: %v", err)
	}
	f, ok := srv.store.GetThread(res.Thread.ID)
	if !ok {
		t.Fatal("fork missing")
	}
	if f.Kind != storepkg.ThreadKindChat || f.ProjectID != storepkg.ChatScratchProjectID {
		t.Fatalf("fork kind/project = %q/%q, want chat/%s", f.Kind, f.ProjectID, storepkg.ChatScratchProjectID)
	}
	if f.SourceThreadID == nil || *f.SourceThreadID != chat.ID || f.ForkedFromThreadID == nil || *f.ForkedFromThreadID != chat.ID {
		t.Fatalf("lineage = source %v forked_from %v", f.SourceThreadID, f.ForkedFromThreadID)
	}
	wantDir := filepath.Join(srv.chatScratchRoot(), f.ID)
	if f.WorktreePath != wantDir || f.WorktreePath == chat.WorktreePath {
		t.Fatalf("worktree_path = %q, want own dir %q (source %q)", f.WorktreePath, wantDir, chat.WorktreePath)
	}
	if st, err := os.Stat(wantDir); err != nil || !st.IsDir() {
		t.Fatalf("fork scratch dir missing: %v", err)
	}
	if f.WorkspaceStrategy != storepkg.WorkspaceStrategyRoot || f.WorkspaceOwnership != storepkg.WorkspaceOwnershipOwned {
		t.Fatalf("workspace = %q/%q", f.WorkspaceStrategy, f.WorkspaceOwnership)
	}
	if res.CopiedMessages != 2 || len(srv.store.ListMessages(f.ID)) != 2 {
		t.Fatalf("copied = %d, messages = %d, want 2", res.CopiedMessages, len(srv.store.ListMessages(f.ID)))
	}
	w := promoteCall(t, srv.handleListChats, "GET", "/api/v1/chats", nil, nil)
	found := false
	for _, c := range decodeBody[[]Thread](t, w) {
		if c.ID == f.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("forked chat not in GET /api/v1/chats: %s", w.Body.String())
	}
	if by := srv.store.ListThreadsBySource(chat.ID); len(by) != 1 || by[0].ID != f.ID {
		t.Fatalf("ListThreadsBySource = %+v", by)
	}
	// Deleting the fork removes only its own scratch dir.
	if err := srv.deleteThread(context.Background(), f.ID); err != nil {
		t.Fatalf("delete fork: %v", err)
	}
	if _, err := os.Stat(wantDir); !os.IsNotExist(err) {
		t.Fatalf("fork scratch survived delete: %v", err)
	}
	if _, err := os.Stat(chat.WorktreePath); err != nil {
		t.Fatalf("source scratch removed by fork delete: %v", err)
	}
}

func TestForkTomteThreadIsRefused(t *testing.T) {
	ts := newTestServerWith(t, nil)
	srv := ts.srv
	code, tm, _ := tomteE2E(t, srv, http.MethodPost, "/api/v1/tomtes", map[string]any{"name": "Forky", "role": "r"})
	if code != http.StatusCreated {
		t.Fatalf("create tomte = %d %v", code, tm)
	}
	tid := str(tm, "thread_id")
	before := len(srv.store.ListThreadsByKind(storepkg.ThreadKindTomte))
	_, err := srv.forkThread(context.Background(), "", tid, forkThreadRequest{})
	wantAPIErr[errConflict](t, err, "fork tomte thread")
	if after := len(srv.store.ListThreadsByKind(storepkg.ThreadKindTomte)); after != before {
		t.Fatalf("tomte thread count %d -> %d: refused fork left a thread", before, after)
	}
}

func TestChatDeleteTomteThreadIsRefusedAndKeepsScratch(t *testing.T) {
	ts := newTestServerWith(t, nil)
	srv := ts.srv
	code, tm, _ := tomteE2E(t, srv, http.MethodPost, "/api/v1/tomtes", map[string]any{"name": "Keeper", "role": "r"})
	if code != http.StatusCreated {
		t.Fatalf("create tomte = %d %v", code, tm)
	}
	tid := str(tm, "thread_id")
	th, _ := srv.store.GetThread(tid)
	if err := os.WriteFile(filepath.Join(th.WorktreePath, "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body, _ := tomteE2E(t, srv, http.MethodDelete, "/api/v1/threads/"+tid, nil)
	if code != http.StatusConflict {
		t.Fatalf("DELETE tomte thread = %d %v, want 409", code, body)
	}
	if !strings.Contains(fmt.Sprint(body), "DELETE /api/v1/tomtes/"+str(tm, "id")) {
		t.Errorf("409 should point at the tomte delete route: %v", body)
	}
	if _, err := os.Stat(filepath.Join(th.WorktreePath, "keep.txt")); err != nil {
		t.Fatalf("tomte scratch touched by refused delete: %v", err)
	}
	if _, ok := srv.store.GetThread(tid); !ok {
		t.Fatal("tomte thread was purged")
	}
}

func TestChatScratchProjectIsImmutableOverHTTP(t *testing.T) {
	srv := promoteTestServer(t)
	mustChat(t, srv, createChatRequest{}) // makes sure __chat__ exists
	id := storepkg.ChatScratchProjectID
	before, _ := srv.store.GetProject(id)
	pv := map[string]string{"id": id, "project_id": id}
	cases := []struct {
		name string
		h    http.HandlerFunc
		body any
	}{
		{"patch", srv.handlePatchProject, map[string]any{"name": "hijack"}},
		{"archive", srv.handleArchiveProject, nil},
		{"unarchive", srv.handleUnarchiveProject, nil},
		{"create thread", srv.handleCreateThread, map[string]any{"title": "x"}},
	}
	for _, tc := range cases {
		w := promoteCall(t, tc.h, "POST", "/x", tc.body, pv)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s on __chat__ = %d %s, want 403", tc.name, w.Code, w.Body.String())
		}
	}
	after, _ := srv.store.GetProject(id)
	if after.Name != before.Name || after.ArchivedAt != nil {
		t.Fatalf("__chat__ project mutated: %+v -> %+v", before, after)
	}
	if n := len(srv.store.ListThreadsByKind(storepkg.ThreadKindProject)); n != 0 {
		t.Fatalf("a project thread was created under __chat__ (%d)", n)
	}
}

func TestPromoteDenyListCoversSecretDirs(t *testing.T) {
	for _, p := range []string{
		"/home/u/.password-store/x", "/home/u/.config/gh", "/home/u/.config/gh/hosts", "/home/u/.config/git/x",
		"/home/u/.docker/cfg", "/home/u/.netrc", "/home/u/.SSH/keys", "/home/u/.Config/GH/x",
		"/home/u/.local/share/keyrings/login", "/private/etc/hosts", "/private/var/db", "/home/u/.AWS",
	} {
		if r := promoteDenyReason(p); r == "" {
			t.Errorf("promoteDenyReason(%q) = \"\", want a deny", p)
		}
	}
	for _, p := range []string{"/home/u/proj", "/home/u/.config/other", "/home/u/proj.sshfoo", "/home/u/dockerfiles", "/home/u/.local/share/other"} {
		if r := promoteDenyReason(p); r != "" {
			t.Errorf("promoteDenyReason(%q) = %q, want allowed", p, r)
		}
	}
}

func TestPromoteHoldReasonNamesProjectAndStartTurn(t *testing.T) {
	_, rule, reason := classifyPromoteToProject(modeStandard, map[string]any{"project_id": "p_1", "start_turn": true})
	if rule != rulePromote || !strings.Contains(reason, "p_1") || !strings.Contains(reason, "start_turn=true") {
		t.Fatalf("reason = %q (rule %s)", reason, rule)
	}
	_, _, reason = classifyPromoteToProject(modeStandard, map[string]any{"project_id": "p_2"})
	if !strings.Contains(reason, "p_2") || !strings.Contains(reason, "start_turn=false") {
		t.Fatalf("reason = %q", reason)
	}
}
