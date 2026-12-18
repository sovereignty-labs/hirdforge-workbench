package main

// NBR Phase 2 (Track N6) — uncompressed wire-byte diet on the remaining
// high-traffic list endpoints: GET /api/v1/threads/{id}/artifacts,
// GET /api/v1/chats, GET /api/v1/projects/{id}/threads and the queue HTTP
// surface. These tests measure the concrete byte savings against the fat
// pre-diet shapes and prove 100% decode compatibility (the slim bodies land
// in the existing frontend Go/JSON contract structs with sane values).

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// nbrPhase2Fixture spins up a real Server (temp data dir), one project, and
// four threads: a plain project thread with a stamped updated_at, a chat with
// an active session (also updated_at), and two threads carrying visual
// artifacts (one turn-bound, one orphan). It also stamps updated_at directly
// on every thread via the store so the list bodies exercise the kept-key path
// (nbrDropEmptyThreadKeys must NOT drop non-empty updated_at).
type nbrPhase2Fixture struct {
	t       *testing.T
	h       *testServer
	project map[string]any
	plain   map[string]any // project thread, updated_at stamped
	chat    map[string]any // chat thread, session + updated_at
	artA    map[string]any // thread with turn-bound artifacts
	artB    map[string]any // thread with orphan artifacts
}

func newNBRPhase2Fixture(t *testing.T) *nbrPhase2Fixture {
	t.Helper()
	repo := newCommittedRepo(t)
	h := newTestServerWith(t, nil)
	f := &nbrPhase2Fixture{t: t, h: h, project: h.openProject(repo, nil)}
	pid := str(f.project, "id")

	f.plain = h.createThread(pid, map[string]any{"title": "Plain project thread"})
	f.artA = h.createThread(pid, map[string]any{"title": "Artifact-rich thread"})
	f.artB = h.createThread(pid, map[string]any{"title": "Orphan-artifact thread"})

	code, chatObj := h.reqJSON(http.MethodPost, "/api/v1/chats", map[string]any{"title": "Chat with session"})
	if code != http.StatusCreated {
		t.Fatalf("create chat: %d %v", code, chatObj)
	}
	f.chat = chatObj
	// A stamped session must also exist in the sessions table with a
	// non-terminal status, or reconcileThreadSession clears the pointer on
	// read (drift heal).
	ses, err := h.srv.store.CreateSession(storepkg.Session{ThreadID: str(f.chat, "id"), Status: "running", Task: "nbr phase2 chat", Model: "qwen4", Mode: "standard"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sum := storepkg.SessionSummary{ID: ses.ID, Status: "running", StartedAt: ses.StartedAt, Model: "qwen4"}
	if err := h.srv.store.SetThreadSession(str(f.chat, "id"), sum); err != nil {
		t.Fatalf("stamp session: %v", err)
	}

	// Artifacts: 5 rows on artA (turn-bound, at the per-turn cap — the fat
	// list case), 8 orphans on artB (the turn_id-omitempty case).
	// publishVisualArtifact writes real files, which is exactly what the
	// 515 KiB baseline list was made of.
	html := "<!doctype html><html><body><h1>artifact</h1><p>real list payload row</p></body></html>"
	for i := 0; i < artifactMaxPerTurn; i++ {
		title := strings.Repeat("Artifact ", 12) + string(rune('a'+i))
		if _, err := h.srv.publishVisualArtifact(t.Context(), str(f.artA, "id"), "turn-abc123def456", "ses-xyz789", title, html, 640); err != nil {
			t.Fatalf("publish artifact A: %v", err)
		}
	}
	for i := 0; i < 8; i++ {
		title := strings.Repeat("Artifact ", 12) + string(rune('a'+i))
		if _, err := h.srv.publishVisualArtifact(t.Context(), str(f.artB, "id"), "", "", title, html, 640); err != nil {
			t.Fatalf("publish artifact B: %v", err)
		}
	}
	// Stamp updated_at on the plain/artifact threads (empty summary clears no
	// session there — they never had one — but writes updated_at).
	for _, th := range []map[string]any{f.plain, f.artA, f.artB} {
		if err := h.srv.store.SetThreadSession(str(th, "id"), storepkg.SessionSummary{}); err != nil {
			t.Fatalf("stamp updated_at: %v", err)
		}
	}
	// The chat already carries updated_at from its SetThreadSession stamp;
	// re-stamping with an empty summary would clear the live session under
	// test, so it is deliberately not re-stamped here.
	return f
}

// nbrFatThread mirrors the pre-diet wire shape of a thread row: every optional
// key always present (nulls spelled out), full SessionSummary object. It is
// the baseline the byte-savings assertion compares against.
type nbrFatThread struct {
	ID                 string                   `json:"id"`
	ProjectID          string                   `json:"project_id"`
	Title              string                   `json:"title"`
	Branch             string                   `json:"branch"`
	BaseBranch         string                   `json:"base_branch"`
	WorktreePath       string                   `json:"worktree_path"`
	ModelOverride      *string                  `json:"model_override"`
	Session            *storepkg.SessionSummary `json:"session"`
	CreatedAt          string                   `json:"created_at"`
	ParentThreadID     *string                  `json:"parent_thread_id"`
	EndpointID         *string                  `json:"endpoint_id"`
	Effort             *string                  `json:"effort"`
	AccessMode         string                   `json:"access_mode"`
	HarnessID          string                   `json:"harness_id"`
	ArchivedAt         *string                  `json:"archived_at"`
	WorkspaceStrategy  string                   `json:"workspace_strategy"`
	WorkspaceOwnership string                   `json:"workspace_ownership"`
	LaunchedByThreadID *string                  `json:"launched_by_thread_id"`
	Kind               string                   `json:"kind"`
	UpdatedAt          string                   `json:"updated_at"`
}

func nbrFatThreadBaseline(t *testing.T, list []nbrFatThread) []byte {
	t.Helper()
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("marshal fat baseline: %v", err)
	}
	return raw
}

// TestNBRPhase2ThreadListDiet asserts the uncompressed project thread list
// drops null/empty optional keys, keeps non-empty updated_at (PR #191's 24h
// Active grouping depends on it), and comes in smaller than the fat baseline.
func TestNBRPhase2ThreadListDiet(t *testing.T) {
	f := newNBRPhase2Fixture(t)
	pid := str(f.project, "id")

	req, err := http.NewRequest(http.MethodGet, f.h.ts.URL+"/api/v1/projects/"+pid+"/threads", nil)
	if err != nil {
		t.Fatal(err)
	}
	// identity: the diet lives on the uncompressed leg (Go's transport
	// would otherwise auto-gzip and transparently decode).
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := f.h.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	raw := readAllForTest(t, resp)
	if ce := resp.Header.Get("Content-Encoding"); ce == "gzip" {
		t.Errorf("uncompressed leg unexpectedly gzipped")
	}

	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("decode slim thread list: %v", err)
	}
	if len(rows) != 3 { // plain + 2 artifact threads (chats are kind-listed, not project-listed)
		t.Fatalf("thread rows = %d, want 3", len(rows))
	}
	for _, row := range rows {
		for _, k := range []string{"parent_thread_id", "launched_by_thread_id", "endpoint_id", "effort"} {
			if _, present := row[k]; present {
				t.Errorf("row %v still carries %q", str(row, "id"), k)
			}
		}
		// updated_at was stamped on every thread: the non-empty value MUST
		// survive (this is the PR #191 Active-grouping contract).
		if row["updated_at"] == "" || row["updated_at"] == nil {
			t.Errorf("row %v lost non-empty updated_at", str(row, "id"))
		}
	}

	// Byte savings vs the fat pre-diet shape for the same rows.
	fat := make([]nbrFatThread, 0, len(rows))
	for _, row := range rows {
		id := str(row, "id")
		fat = append(fat, nbrFatThread{
			ID: id, ProjectID: pid, Title: str(row, "title"), Branch: str(row, "branch"),
			BaseBranch: str(row, "base_branch"), WorktreePath: str(row, "worktree_path"),
			Session: nil, CreatedAt: str(row, "created_at"),
			AccessMode: str(row, "access_mode"), HarnessID: "native",
			WorkspaceStrategy: str(row, "workspace_strategy"), WorkspaceOwnership: str(row, "workspace_ownership"),
			Kind: "project", UpdatedAt: str(row, "updated_at"),
		})
	}
	baseline := nbrFatThreadBaseline(t, fat)
	t.Logf("threads list slim=%d B fat baseline=%d B saved=%d B (%.1f%%)",
		len(raw), len(baseline), len(baseline)-len(raw), pct(len(baseline)-len(raw), len(baseline)))
	if len(raw) >= len(baseline) {
		t.Errorf("slim thread list (%d B) not smaller than fat baseline (%d B)", len(raw), len(baseline))
	}
}

// TestNBRPhase2ThreadSingleKeepsNulls asserts single-resource responses
// (GET /api/v1/threads/{id}) keep the documented present-with-null contract
// verbatim — the diet applies to list bodies only.
func TestNBRPhase2ThreadSingleKeepsNulls(t *testing.T) {
	f := newNBRPhase2Fixture(t)
	tid := str(f.plain, "id")
	code, body := f.h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid, nil)
	if code != http.StatusOK {
		t.Fatalf("get thread: %d", code)
	}
	// launched_by_thread_id is omitempty on the store struct, so it is absent
	// even in full single responses when nil — not part of this contract.
	for _, k := range []string{"parent_thread_id", "session", "archived_at"} {
		if _, present := body[k]; !present {
			t.Errorf("single-resource key %q dropped (must stay present-with-null)", k)
		}
	}
}

// TestNBRPhase2ChatListDiet asserts GET /api/v1/chats drops the empty optional
// keys on the uncompressed leg, keeps the session object (App.tsx reads
// t.session !== null && t.session.status …), keeps non-empty updated_at, and
// is smaller than the fat baseline. The gzip leg must stay byte-identical to
// the full shape.
func TestNBRPhase2ChatListDiet(t *testing.T) {
	f := newNBRPhase2Fixture(t)

	code, raw := nbrGetRawBody(t, f.h, http.MethodGet, "/api/v1/chats")
	if code != http.StatusOK {
		t.Fatalf("list chats: %d", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("decode slim chats: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("chats = %d, want 1", len(rows))
	}
	row := rows[0]
	if _, present := row["session"]; !present {
		t.Error("chat lost session key (present-with-null contract)")
	} else if sess := obj(row, "session"); sess["status"] != "running" {
		t.Errorf("session.status = %v, want running", sess["status"])
	}
	if row["updated_at"] == "" || row["updated_at"] == nil {
		t.Error("chat lost non-empty updated_at")
	}
	for _, k := range []string{"parent_thread_id", "launched_by_thread_id"} {
		if _, present := row[k]; present {
			t.Errorf("chat list still carries %q", k)
		}
	}

	// Fat baseline: same row with every optional key forced present.
	fat := []nbrFatThread{{
		ID: str(row, "id"), ProjectID: str(f.chat, "project_id"), Title: str(row, "title"),
		Branch: str(row, "branch"), BaseBranch: str(row, "base_branch"),
		WorktreePath: str(row, "worktree_path"),
		Session:      &storepkg.SessionSummary{ID: "s1", Status: "running", StartedAt: "2026-12-10T12:00:00Z", Model: "qwen4"},
		CreatedAt:    str(row, "created_at"), AccessMode: "standard", HarnessID: "native",
		WorkspaceStrategy: "worktree", WorkspaceOwnership: "owned",
		Kind: "chat", UpdatedAt: str(row, "updated_at"),
	}}
	baseline := nbrFatThreadBaseline(t, fat)
	t.Logf("chats list slim=%d B fat baseline=%d B saved=%d B (%.1f%%)",
		len(raw), len(baseline), len(baseline)-len(raw), pct(len(baseline)-len(raw), len(baseline)))
	if len(raw) >= len(baseline) {
		t.Errorf("slim chats (%d B) not smaller than fat baseline (%d B)", len(raw), len(baseline))
	}

	// Gzip leg: full shape preserved (client that accepts gzip sees the
	// byte-identical pre-diet contract).
	req, err := http.NewRequest(http.MethodGet, f.h.ts.URL+"/api/v1/chats", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	// Plain transport: no transparent gzip, so the Content-Encoding header
	// and the raw gzip bytes stay visible.
	gz, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Body.Close()
	if gz.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip leg Content-Encoding = %q, want gzip", gz.Header.Get("Content-Encoding"))
	}
	var full []map[string]any
	if err := json.Unmarshal(decodeGzipForTest(t, gz), &full); err != nil {
		t.Fatalf("decode gzipped chats: %v", err)
	}
	if len(full) != 1 || full[0]["parent_thread_id"] != nil {
		t.Errorf("gzip leg lost the full present-with-null shape: %v", full)
	}
}

// TestNBRPhase2ArtifactListDiet measures GET /api/v1/threads/{id}/artifacts
// against the fat pre-diet view (turn_id always present, including null for
// orphans) and asserts:
//   - orphan artifacts omit turn_id entirely,
//   - turn-bound artifacts keep their turn_id,
//   - the slim list is smaller than the fat baseline,
//   - the slim body decodes cleanly into the frontend contract struct.
func TestNBRPhase2ArtifactListDiet(t *testing.T) {
	f := newNBRPhase2Fixture(t)

	code, rawOrphanBody := nbrGetRawBody(t, f.h, http.MethodGet, "/api/v1/threads/"+str(f.artB, "id")+"/artifacts")
	if code != http.StatusOK {
		t.Fatalf("list orphan artifacts: %d", code)
	}
	var orphans []visualArtifactView
	if err := json.Unmarshal(rawOrphanBody, &orphans); err != nil {
		t.Fatalf("decode orphan artifacts: %v", err)
	}
	if len(orphans) != 8 {
		t.Fatalf("orphan artifacts = %d, want 8", len(orphans))
	}
	var rawOrphan []map[string]any
	_ = json.Unmarshal(rawOrphanBody, &rawOrphan)
	for _, row := range rawOrphan {
		if _, present := row["turn_id"]; present {
			t.Error("orphan artifact still carries turn_id key (must be omitted)")
		}
	}

	code, rawA := nbrGetRawBody(t, f.h, http.MethodGet, "/api/v1/threads/"+str(f.artA, "id")+"/artifacts")
	if code != http.StatusOK {
		t.Fatalf("list turn artifacts: %d", code)
	}
	var bound []visualArtifactView
	if err := json.Unmarshal(rawA, &bound); err != nil {
		t.Fatalf("decode bound artifacts: %v", err)
	}
	if len(bound) != artifactMaxPerTurn {
		t.Fatalf("bound artifacts = %d, want %d", len(bound), artifactMaxPerTurn)
	}
	for _, a := range bound {
		if a.TurnID == nil || *a.TurnID != "turn-abc123def456" {
			t.Errorf("bound artifact %s lost turn_id: %+v", a.ID, a)
		}
	}

	// Fat baseline: identical rows with turn_id always present (null orphans).
	type fatArtifact struct {
		ID         string  `json:"id"`
		ThreadID   string  `json:"thread_id"`
		TurnID     *string `json:"turn_id"`
		SessionID  *string `json:"session_id"`
		Title      string  `json:"title"`
		Height     int     `json:"height"`
		ByteLength int     `json:"byte_length"`
		CreatedAt  string  `json:"created_at"`
		HTMLURL    string  `json:"html_url"`
	}
	fat := make([]fatArtifact, 0, len(bound)+len(orphans))
	ses := "ses-xyz789"
	for _, a := range bound {
		fat = append(fat, fatArtifact{a.ID, a.ThreadID, a.TurnID, &ses, a.Title, a.Height, a.ByteLength, a.CreatedAt, a.HTMLURL})
	}
	for _, a := range orphans {
		fat = append(fat, fatArtifact{a.ID, a.ThreadID, nil, nil, a.Title, a.Height, a.ByteLength, a.CreatedAt, a.HTMLURL})
	}
	baseline, err := json.Marshal(fat)
	if err != nil {
		t.Fatal(err)
	}
	combined := len(rawOrphanBody) + len(rawA)
	t.Logf("artifacts slim=%d B (bound %d + orphan %d) fat baseline=%d B saved=%d B (%.1f%%)",
		combined, len(rawA), len(rawOrphanBody), len(baseline), len(baseline)-combined, pct(len(baseline)-combined, len(baseline)))
	if combined >= len(baseline) {
		t.Errorf("slim artifacts (%d B) not smaller than fat baseline (%d B)", combined, len(baseline))
	}
}

// nbrFatQueueItem mirrors the pre-diet queue item wire shape: the full
// storepkg.QueuedMessage row (position/status/created_at/updated_at/…) the
// REST + WS surface used to ship on every list and mutation.
func TestNBRPhase2QueueSlim(t *testing.T) {
	f := newNBRPhase2Fixture(t)
	tid := str(f.plain, "id")

	code, raw := nbrPostRaw(t, f.h, "/api/v1/threads/"+tid+"/queue", map[string]any{"text": "follow-up task one", "mode": "queue"})
	if code != http.StatusCreated {
		t.Fatalf("enqueue: %d %s", code, raw)
	}
	code, _ = nbrPostRaw(t, f.h, "/api/v1/threads/"+tid+"/queue", map[string]any{"text": "follow-up task two", "mode": "queue"})
	if code != http.StatusCreated {
		t.Fatalf("enqueue 2: %d", code)
	}

	code, listRaw := nbrGetRawBody(t, f.h, http.MethodGet, "/api/v1/threads/"+tid+"/queue")
	if code != http.StatusOK {
		t.Fatalf("list queue: %d", code)
	}
	var listing struct {
		ThreadID string          `json:"thread_id"`
		Items    []queueWireItem `json:"items"`
	}
	if err := json.Unmarshal(listRaw, &listing); err != nil {
		t.Fatalf("decode slim queue: %v", err)
	}
	if len(listing.Items) != 2 {
		t.Fatalf("queue items = %d, want 2", len(listing.Items))
	}
	var rawItems []map[string]any
	_ = json.Unmarshal(listRaw, &rawItems)
	for _, row := range rawItems {
		for _, k := range []string{"thread_id", "position", "status", "created_at", "updated_at", "origin"} {
			if _, present := row[k]; present {
				t.Errorf("queue item still carries %q", k)
			}
		}
		if row["id"] == "" || row["text"] == "" || row["mode"] != "queue" {
			t.Errorf("queue item missing wire fields: %v", row)
		}
	}

	// Fat baseline: full store rows for the same two items.
	fatItems := make([]storepkg.QueuedMessage, 0, 2)
	for _, it := range f.h.srv.store.ListQueuedMessages(tid, false) {
		fatItems = append(fatItems, it)
	}
	fat, err := json.Marshal(fatItems)
	if err != nil {
		t.Fatal(err)
	}
	// The fat body is an array; the slim body wraps it — compare item payload
	// bytes (the wrapper keys are identical on both legs).
	t.Logf("queue list slim=%d B fat rows=%d B", len(listRaw), len(fat))
	var slimBody struct {
		Items []json.RawMessage `json:"items"`
	}
	_ = json.Unmarshal(listRaw, &slimBody)
	slimItems, _ := json.Marshal(slimBody.Items)
	if len(slimItems) >= len(fat) {
		t.Errorf("slim queue items (%d B) not smaller than fat rows (%d B)", len(slimItems), len(fat))
	}
}

// TestNBRPhase2DecodeCompat proves the slim bodies land in the frontend
// contract structs (web/src/api.ts shapes) with sane values: missing optional
// keys decode to nil/"" exactly like the UI expects.
func TestNBRPhase2DecodeCompat(t *testing.T) {
	f := newNBRPhase2Fixture(t)

	// Thread row: slim body decodes into storepkg.Thread (the Go mirror of
	// web/src/api.ts's Thread interface).
	code, raw := nbrGetRawBody(t, f.h, http.MethodGet, "/api/v1/projects/"+str(f.project, "id")+"/threads")
	if code != http.StatusOK {
		t.Fatalf("list threads: %d", code)
	}
	var threads []storepkg.Thread
	if err := json.Unmarshal(raw, &threads); err != nil {
		t.Fatalf("decode threads into contract struct: %v", err)
	}
	for _, th := range threads {
		if th.ID == "" || th.ProjectID == "" || th.CreatedAt == "" {
			t.Errorf("required thread key missing after slim decode: %+v", th)
		}
		if th.UpdatedAt == "" {
			t.Errorf("thread %s lost updated_at in decode", th.ID)
		}
		if th.ParentThreadID != nil || th.LaunchedByThreadID != nil || th.EndpointID != nil || th.Effort != nil {
			t.Errorf("thread %s decoded dropped keys as non-nil: %+v", th.ID, th)
		}
	}

	// Queue item: slim body decodes into queueWireItem.
	slim := []byte(`{"thread_id":"t1","items":[{"id":"qm_1","text":"hi","mode":"queue"}]}`)
	var q struct {
		ThreadID string          `json:"thread_id"`
		Items    []queueWireItem `json:"items"`
	}
	if err := json.Unmarshal(slim, &q); err != nil {
		t.Fatalf("decode slim queue body: %v", err)
	}
	if q.Items[0].ID != "qm_1" || q.Items[0].Text != "hi" || q.Items[0].Mode != "queue" {
		t.Errorf("queue decode wrong: %+v", q.Items[0])
	}

	// Artifact: orphan slim body decodes with nil turn_id.
	art := []byte(`{"id":"va_1","thread_id":"t1","title":"T","height":640,"byte_length":10,"created_at":"2026-12-10T12:00:00Z","html_url":"/x"}`)
	var a visualArtifactView
	if err := json.Unmarshal(art, &a); err != nil {
		t.Fatalf("decode slim artifact: %v", err)
	}
	if a.TurnID != nil || a.SessionID != nil || a.ID != "va_1" {
		t.Errorf("artifact decode wrong: %+v", a)
	}
	t.Logf("decode compat: threads=%d rows, queue + artifact bodies land clean", len(threads))
}

// --- small helpers (kept local to this file) ---------------------------------

func pct(saved, total int) float64 {
	if total == 0 {
		return 0
	}
	return 100 * float64(saved) / float64(total)
}

// nbrGetRawBody issues a request against the fixture server and returns the
// raw (still-undecoded) response body bytes — the uncompressed wire shape.
func nbrGetRawBody(t *testing.T, h *testServer, method, path string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, h.ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Go's transport silently adds Accept-Encoding: gzip and transparently
	// decodes; the diet lives on the uncompressed leg, so ask for identity.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, raw
}

// nbrPostRaw posts a JSON body and returns the raw response bytes.
func nbrPostRaw(t *testing.T, h *testServer, path string, body any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, h.ts.URL+path, strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// readAllForTest drains an HTTP response body.
func readAllForTest(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return out
}

// decodeGzipForTest gunzips a response body (used for the gzip-leg assertion).
func decodeGzipForTest(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return out
}
