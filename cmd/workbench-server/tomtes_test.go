package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentpolicy "github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// tomteHarness is a test server plus its own mux of just the Tomte routes
// (the real Handler() wires them in a later wave; these tests do not depend
// on that wiring).
type tomteHarness struct {
	*testServer
	api *httptest.Server
}

func newTomteHarness(t *testing.T, mutate func(*Config)) *tomteHarness {
	t.Helper()
	h := newTestServerWith(t, mutate)
	mux := http.NewServeMux()
	h.srv.registerTomteRoutes(mux)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	return &tomteHarness{testServer: h, api: api}
}

func (h *tomteHarness) call(method, path string, body any) (int, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.api.URL+path, rdr)
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := h.api.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (h *tomteHarness) obj(method, path string, body any) (int, map[string]any) {
	h.t.Helper()
	code, raw := h.call(method, path, body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return code, m
}

func (h *tomteHarness) createTomte(body map[string]any) map[string]any {
	h.t.Helper()
	code, m := h.obj(http.MethodPost, "/api/v1/tomtes", body)
	if code != http.StatusCreated {
		h.t.Fatalf("create tomte: status = %d, body = %v", code, m)
	}
	return m
}

func (h *tomteHarness) view(id string) map[string]any {
	h.t.Helper()
	code, m := h.obj(http.MethodGet, "/api/v1/tomtes/"+id, nil)
	if code != http.StatusOK {
		h.t.Fatalf("get tomte %s: status = %d, body = %v", id, code, m)
	}
	return obj(m, "tomte")
}

func num(m map[string]any, key string) int {
	f, _ := m[key].(float64)
	return int(f)
}

func (h *tomteHarness) mustTomte(id string) storepkg.Tomte {
	h.t.Helper()
	tm, ok := h.srv.store.GetTomte(id)
	if !ok {
		h.t.Fatalf("tomte %s not in store", id)
	}
	return tm
}

// --- autonomy <-> policy -------------------------------------------------------

func TestTomteAutonomyToAccessMode(t *testing.T) {
	for level, want := range map[string]string{
		"ask_first": modeManaged,
		"chores":    modeStandard,
		"trusted":   modeUnmanaged,
	} {
		got, err := tomteAutonomyToAccessMode(level)
		if err != nil || got != want {
			t.Errorf("%s -> %q, %v; want %q", level, got, err, want)
		}
	}
	for _, bad := range []string{"", "root", "TRUSTED", "yolo", "unmanaged"} {
		if got, err := tomteAutonomyToAccessMode(bad); err == nil || got != "" {
			t.Errorf("%q -> %q, %v; want a refusal", bad, got, err)
		} else if _, ok := err.(errInvalid); !ok {
			t.Errorf("%q: error is %T, want errInvalid (400)", bad, err)
		}
	}
}

// TestTomteTrustedNeverBypassesPolicy pins the D57 invariant: autonomy is a
// label over an existing access mode and cannot reach past policy.go. The
// highest level (trusted -> unmanaged) is classified by the same tier table
// as any unmanaged thread, so the effects that reach outside the worktree
// stay held or denied.
func TestTomteTrustedNeverBypassesPolicy(t *testing.T) {
	mode, err := tomteAutonomyToAccessMode(storepkg.TomteAutonomyTrusted)
	if err != nil || mode != modeUnmanaged {
		t.Fatalf("trusted -> %q, %v", mode, err)
	}
	const ws = "/work/tomte"

	// D57: elevated host_exec is held in EVERY mode, opsd configured...
	for _, m := range []string{modeManaged, modeStandard, mode} {
		tier, rule, _ := classifyFull(m, hostExecToolName, map[string]any{"command": "systemctl restart x", "elevated": true}, ws, "", nil, true)
		if tier != tierHeld || rule != ruleHostExecElevated {
			t.Errorf("mode %s: elevated host_exec = %s/%s, want held/%s", m, tier, rule, ruleHostExecElevated)
		}
		// ...and denied (never free) where opsd is not configured.
		tier, rule, _ = classifyFull(m, hostExecToolName, map[string]any{"command": "systemctl restart x", "elevated": true}, ws, "", nil, false)
		if tier != tierDenied || rule != ruleHostExecElevatedUnavailable {
			t.Errorf("mode %s: elevated host_exec without opsd = %s/%s, want denied/%s", m, tier, rule, ruleHostExecElevatedUnavailable)
		}
	}
	// Catastrophic host commands are denied at trusted.
	if tier, rule, _ := classifyFull(mode, hostExecToolName, map[string]any{"command": "mkfs.ext4 /dev/sda1"}, ws, "", nil, true); tier != tierDenied || rule != ruleHostExecCatastrophic {
		t.Errorf("unmanaged catastrophic host_exec = %s/%s, want denied/%s", tier, rule, ruleHostExecCatastrophic)
	}
	// git push stays held through exec and host_exec at trusted.
	if tier, rule, _ := classifyFull(mode, hostExecToolName, map[string]any{"command": "git push origin main"}, ws, "", nil, true); tier != tierHeld || rule != ruleExecPush {
		t.Errorf("unmanaged host_exec git push = %s/%s, want held/%s", tier, rule, ruleExecPush)
	}
	if tier, rule, _ := classifyFull(mode, "exec", map[string]any{"command": "git push origin main"}, ws, "", nil, true); tier != tierHeld || rule != ruleExecPush {
		t.Errorf("unmanaged exec git push = %s/%s, want held/%s", tier, rule, ruleExecPush)
	}
	// A write outside the worktree is denied at trusted.
	if tier, _, _ := classifyFull(mode, "write", map[string]any{"path": "/etc/cron.d/x"}, ws, "", nil, true); tier != tierDenied {
		t.Errorf("unmanaged write outside the worktree = %s, want denied", tier)
	}
	// promote_to_project naming a filesystem path is held even at trusted
	// (it reaches outside the worktree boundary); an id-only promote is the
	// only free shape, and only unmanaged.
	if tier, rule, _ := classifyFull(mode, promoteToProjectToolName, map[string]any{"project_path": "/tmp/x"}, ws, "", nil, true); tier != tierHeld || rule != rulePromotePath {
		t.Errorf("unmanaged promote_to_project by path = %s/%s, want held/%s", tier, rule, rulePromotePath)
	}
	if tier, _, _ := classifyFull(mode, promoteToProjectToolName, map[string]any{"projectPath": "/tmp/x"}, ws, "", nil, true); tier != tierHeld {
		t.Errorf("unmanaged promote_to_project by camelCase path = %s, want held", tier)
	}
	if tier, _, _ := classifyFull(mode, promoteToProjectToolName, map[string]any{"project_id": "p_1", "create_project": true}, ws, "", nil, true); tier != tierHeld {
		t.Errorf("unmanaged promote_to_project create_project = %s, want held", tier)
	}
}

// --- CRUD ---------------------------------------------------------------------

func TestTomteCRUD(t *testing.T) {
	h := newTomteHarness(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")

	code, raw := h.call(http.MethodGet, "/api/v1/tomtes", nil)
	if code != http.StatusOK || strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("empty list = %d %q, want 200 []", code, raw)
	}

	created := h.createTomte(map[string]any{
		"name": "Nisse", "role": "Morning Farmhand", "soul_md": "You keep the farm.",
		"project_ids": []string{pid}, "loop_preset": "verify-fix",
	})
	id := str(created, "id")
	// NBR payload diet: nullable optional keys (endpoint_id, schedule_id,
	// schedule_summary, active_loop, last_run_at) may now ride omitempty and
	// be absent on the wire; the required keys below must always be present.
	for _, key := range []string{"id", "name", "role", "soul_md", "project_ids", "harness", "model", "autonomy_level",
		"thread_id", "paused", "mood", "evidence_chip", "pending_holds",
		"pending_questions", "created_at", "updated_at"} {
		if _, ok := created[key]; !ok {
			t.Errorf("created tomte is missing wire key %q: %v", key, created)
		}
	}
	if str(created, "autonomy_level") != "ask_first" || str(created, "mood") != "asleep" || str(created, "evidence_chip") != "idle" {
		t.Fatalf("defaults: %v", created)
	}
	tid := str(created, "thread_id")
	th, ok := h.srv.store.GetThread(tid)
	if !ok {
		t.Fatalf("backing thread %s missing", tid)
	}
	if th.Kind != storepkg.ThreadKindTomte || th.AccessMode != modeManaged || th.ProjectID != pid {
		t.Fatalf("backing thread = kind %q mode %q project %q", th.Kind, th.AccessMode, th.ProjectID)
	}
	if th.WorkspaceStrategy != storepkg.WorkspaceStrategyWorktree {
		t.Fatalf("backing thread workspace_strategy = %q, want worktree", th.WorkspaceStrategy)
	}
	if th.WorkspaceOwnership != storepkg.WorkspaceOwnershipOwned {
		t.Fatalf("backing thread workspace_ownership = %q, want owned", th.WorkspaceOwnership)
	}
	if th.WorktreePath == "" || th.WorktreePath == repo {
		t.Fatalf("backing thread worktree = %q, want an isolated owned worktree (not the project root)", th.WorktreePath)
	}
	if st, err := os.Stat(filepath.Join(th.WorktreePath, ".git")); err != nil || st == nil {
		t.Fatalf("tomte worktree %s missing a .git entry: %v", th.WorktreePath, err)
	}
	if br := gitOut(t, th.WorktreePath, "branch", "--show-current"); br != "wb/tomte/"+id {
		t.Fatalf("tomte worktree branch = %q, want wb/tomte/%s", br, id)
	}
	if out := gitOut(t, repo, "status", "--porcelain"); out != "" {
		t.Fatalf("a git-bound tomte dirtied the project root: %s", out)
	}
	if th.Title != "Nisse — Morning Farmhand" {
		t.Fatalf("title = %q", th.Title)
	}

	// GET detail: held/questions/journal are arrays, never null.
	code, detail := h.obj(http.MethodGet, "/api/v1/tomtes/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("get: %d %v", code, detail)
	}
	for _, key := range []string{"held", "questions", "journal"} {
		if _, ok := detail[key].([]any); !ok {
			t.Errorf("detail.%s = %#v, want an array", key, detail[key])
		}
	}

	// PATCH: autonomy syncs the thread's access mode; name/role sync the title.
	code, patched := h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"autonomy_level": "trusted", "name": "Vard", "role": "Watch"})
	if code != http.StatusOK {
		t.Fatalf("patch: %d %v", code, patched)
	}
	if str(patched, "autonomy_level") != "trusted" || str(patched, "name") != "Vard" || str(patched, "soul_md") != "You keep the farm." {
		t.Fatalf("patched view = %v", patched)
	}
	th, _ = h.srv.store.GetThread(tid)
	if th.AccessMode != modeUnmanaged || th.Title != "Vard — Watch" || th.Kind != storepkg.ThreadKindTomte {
		t.Fatalf("after patch thread = mode %q title %q kind %q", th.AccessMode, th.Title, th.Kind)
	}
	// A bad patch changes nothing.
	if code, _ := h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"autonomy_level": "yolo", "name": "Nope"}); code != http.StatusBadRequest {
		t.Fatalf("bad autonomy patch = %d, want 400", code)
	}
	if got := h.mustTomte(id); got.Name != "Vard" || got.AutonomyLevel != "trusted" {
		t.Fatalf("a refused patch changed the tomte: %+v", got)
	}
	if code, _ := h.obj(http.MethodPatch, "/api/v1/tomtes/tomte_nope", map[string]any{"name": "x"}); code != http.StatusNotFound {
		t.Fatalf("patch missing = %d, want 404", code)
	}

	// List.
	code, raw = h.call(http.MethodGet, "/api/v1/tomtes", nil)
	var list []map[string]any
	if code != http.StatusOK || json.Unmarshal(raw, &list) != nil || len(list) != 1 || str(list[0], "id") != id {
		t.Fatalf("list = %d %s", code, raw)
	}

	// DELETE: 204, row gone, thread archived (not deleted), repo untouched.
	if code, _ := h.call(http.MethodDelete, "/api/v1/tomtes/"+id, nil); code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", code)
	}
	if code, _ := h.obj(http.MethodGet, "/api/v1/tomtes/"+id, nil); code != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", code)
	}
	if th, ok := h.srv.store.GetThread(tid); !ok || th.ArchivedAt == nil {
		t.Fatalf("backing thread after delete = %+v ok=%v, want archived", th, ok)
	}
	if _, err := os.Stat(repo); err != nil {
		t.Fatalf("deleting a tomte touched the project root: %v", err)
	}
	if code, _ := h.call(http.MethodDelete, "/api/v1/tomtes/"+id, nil); code != http.StatusNotFound {
		t.Fatalf("second delete = %d, want 404", code)
	}
}

func TestTomteScratchWorkspaces(t *testing.T) {
	h := newTomteHarness(t, nil)

	// No project: anchored on the hidden chat project, in its own directory.
	bare := h.createTomte(map[string]any{"name": "Solo", "role": "Wanderer"})
	th, _ := h.srv.store.GetThread(str(bare, "thread_id"))
	wantDir := filepath.Join(h.dataDir, "tomte-scratch", str(bare, "id"))
	if th.ProjectID != storepkg.ChatScratchProjectID || th.WorktreePath != wantDir {
		t.Fatalf("project-less tomte thread = project %q worktree %q, want %q %q", th.ProjectID, th.WorktreePath, storepkg.ChatScratchProjectID, wantDir)
	}
	if st, err := os.Stat(wantDir); err != nil || !st.IsDir() {
		t.Fatalf("scratch dir missing: %v", err)
	}
	if th.WorkspaceOwnership != storepkg.WorkspaceOwnershipExternal {
		t.Fatalf("scratch ownership = %q, want external (never cleaned up by the server)", th.WorkspaceOwnership)
	}
	// The hidden project never shows up in the project list.
	for _, p := range h.srv.store.ListProjects() {
		if p.ID == storepkg.ChatScratchProjectID {
			t.Fatal("chat scratch project leaked into ListProjects")
		}
	}

	// A non-git first project: the thread is anchored there but works in scratch.
	plain := h.openProject(newPlainDir(t), map[string]any{"git_init_declined": true})
	ng := h.createTomte(map[string]any{"name": "Plain", "role": "Reader", "project_ids": []string{str(plain, "id")}})
	th, _ = h.srv.store.GetThread(str(ng, "thread_id"))
	if th.ProjectID != str(plain, "id") || th.WorktreePath != filepath.Join(h.dataDir, "tomte-scratch", str(ng, "id")) {
		t.Fatalf("non-git tomte thread = project %q worktree %q", th.ProjectID, th.WorktreePath)
	}
	if th.WorkspaceStrategy != storepkg.WorkspaceStrategyExistingWorktree || th.WorkspaceOwnership != storepkg.WorkspaceOwnershipExternal {
		t.Fatalf("non-git tomte workspace = %q/%q, want existing_worktree/external (scratch unchanged)", th.WorkspaceStrategy, th.WorkspaceOwnership)
	}
}

// TestTomteGitBoundWorktreeIsolation: a git-bound Tomte gets an isolated owned
// worktree (branch wb/tomte/<tomteID>) — never the operator's project root —
// and a second git-bound Tomte gets a different worktree.
func TestTomteGitBoundWorktreeIsolation(t *testing.T) {
	h := newTomteHarness(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")

	a := h.createTomte(map[string]any{"name": "Ada", "role": "Farmer", "project_ids": []string{pid}})
	b := h.createTomte(map[string]any{"name": "Bo", "role": "Farmer", "project_ids": []string{pid}})
	for _, tm := range []map[string]any{a, b} {
		th, ok := h.srv.store.GetThread(str(tm, "thread_id"))
		if !ok {
			t.Fatalf("backing thread of %s missing", str(tm, "id"))
		}
		if th.WorkspaceStrategy != storepkg.WorkspaceStrategyWorktree {
			t.Fatalf("%s backing thread workspace_strategy = %q, want worktree", str(tm, "id"), th.WorkspaceStrategy)
		}
		if th.WorkspaceOwnership != storepkg.WorkspaceOwnershipOwned {
			t.Fatalf("%s backing thread workspace_ownership = %q, want owned", str(tm, "id"), th.WorkspaceOwnership)
		}
		if th.WorktreePath == "" || th.WorktreePath == repo {
			t.Fatalf("%s worktree = %q, want an isolated worktree (never the project root)", str(tm, "id"), th.WorktreePath)
		}
		if br := gitOut(t, th.WorktreePath, "branch", "--show-current"); br != "wb/tomte/"+str(tm, "id") {
			t.Fatalf("%s worktree branch = %q, want wb/tomte/%s", str(tm, "id"), br, str(tm, "id"))
		}
	}
	ta, _ := h.srv.store.GetThread(str(a, "thread_id"))
	tb, _ := h.srv.store.GetThread(str(b, "thread_id"))
	if ta.WorktreePath == tb.WorktreePath {
		t.Fatalf("two git-bound tomtes share the worktree %q", ta.WorktreePath)
	}
	// The project root is never dirtied by the Tomte worktrees themselves.
	if out := gitOut(t, repo, "status", "--porcelain"); out != "" {
		t.Fatalf("project root dirty after creating git-bound tomtes: %s", out)
	}
}

func TestTomteValidation(t *testing.T) {
	h := newTomteHarness(t, nil)
	live := h.openProject(newCommittedRepo(t), nil)
	archived := h.openProject(newCommittedRepo(t), nil)
	if err := h.srv.store.ArchiveProject(str(archived, "id")); err != nil {
		t.Fatal(err)
	}
	threadsBefore := len(h.srv.store.ListThreadsByKind(storepkg.ThreadKindTomte))

	cases := []struct {
		name string
		body map[string]any
	}{
		{"missing name", map[string]any{"role": "r"}},
		{"blank name", map[string]any{"name": "  ", "role": "r"}},
		{"missing role", map[string]any{"name": "n"}},
		{"name too long", map[string]any{"name": strings.Repeat("n", 81), "role": "r"}},
		{"role too long", map[string]any{"name": "n", "role": strings.Repeat("r", 121)}},
		{"multiline name", map[string]any{"name": "a\nb", "role": "r"}},
		{"bad autonomy", map[string]any{"name": "n", "role": "r", "autonomy_level": "yolo"}},
		{"chat scratch project", map[string]any{"name": "n", "role": "r", "project_ids": []string{"__chat__"}}},
		{"unknown project", map[string]any{"name": "n", "role": "r", "project_ids": []string{"p_nope"}}},
		{"archived project", map[string]any{"name": "n", "role": "r", "project_ids": []string{str(archived, "id")}}},
		{"unknown harness", map[string]any{"name": "n", "role": "r", "harness": "no-such-harness"}},
		{"unknown endpoint", map[string]any{"name": "n", "role": "r", "endpoint_id": "e_nope"}},
		{"unknown field", map[string]any{"name": "n", "role": "r", "bogus": 1}},
		{"webhook schedule", map[string]any{"name": "n", "role": "r", "schedule": map[string]any{"type": "webhook"}}},
		{"too-fast interval", map[string]any{"name": "n", "role": "r", "schedule": map[string]any{"type": "interval", "every_ms": 10}}},
	}
	for _, c := range cases {
		if code, body := h.obj(http.MethodPost, "/api/v1/tomtes", c.body); code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (%v)", c.name, code, body)
		}
	}
	// Absence of side effects: no row, no thread, no scheduled task survives.
	if n := len(h.srv.store.ListTomtes()); n != 0 {
		t.Errorf("refused creates left %d tomte rows", n)
	}
	if n := len(h.srv.store.ListThreadsByKind(storepkg.ThreadKindTomte)); n != threadsBefore {
		t.Errorf("refused creates left %d tomte threads", n-threadsBefore)
	}
	if n := len(h.srv.store.ListScheduledTasks("")); n != 0 {
		t.Errorf("refused creates left %d scheduled tasks", n)
	}
	// A valid create on the live project still works afterward.
	h.createTomte(map[string]any{"name": "ok", "role": "r", "project_ids": []string{str(live, "id")}})
}

// --- the mood law -------------------------------------------------------------

func TestTomteDeriveMoodTable(t *testing.T) {
	loop := &tomteActiveLoopView{ID: "l", Iteration: 2, MaxIterations: 5}
	fail := &tomteActivity{Outcome: tomteOutcomeFailure, Chip: "exit 2"}
	ok := &tomteActivity{Outcome: tomteOutcomeSuccess, Chip: "done"}
	neutral := &tomteActivity{Outcome: tomteOutcomeNeutral}
	cases := []struct {
		name       string
		f          tomteMoodFacts
		mood, chip string
	}{
		{"idle", tomteMoodFacts{}, "asleep", "idle"},
		{"paused", tomteMoodFacts{Paused: true}, "asleep", "paused"},
		{"cancelled is at rest", tomteMoodFacts{Last: neutral}, "asleep", "idle"},
		{"done", tomteMoodFacts{Last: ok}, "done", "done"},
		{"unwell", tomteMoodFacts{Last: fail}, "unwell", "exit 2"},
		{"working session", tomteMoodFacts{SessionLive: true, Last: ok}, "working", "running"},
		{"working loop", tomteMoodFacts{ActiveLoop: loop}, "working", "loop #2/5"},
		{"working beats failure", tomteMoodFacts{SessionLive: true, Last: fail}, "working", "running"},
		{"hold beats working", tomteMoodFacts{PendingHolds: 2, ActiveLoop: loop, SessionLive: true}, "needs_you", "2 holds"},
		{"question beats working", tomteMoodFacts{PendingQuestions: 1, SessionLive: true}, "needs_you", "1 question"},
		{"both", tomteMoodFacts{PendingHolds: 1, PendingQuestions: 3}, "needs_you", "1 hold · 3 questions"},
		{"hold beats paused", tomteMoodFacts{PendingHolds: 1, Paused: true}, "needs_you", "1 hold"},
	}
	for _, c := range cases {
		mood, chip := deriveTomteMood(c.f)
		if mood != c.mood || chip != c.chip {
			t.Errorf("%s: got %s/%q, want %s/%q", c.name, mood, chip, c.mood, c.chip)
		}
	}
}

// A successful round cools down: done within tomteDoneCooldown of finishing,
// asleep after it. needs_you and unwell never auto-sleep.
func TestTomteMoodDoneCooldown(t *testing.T) {
	base := time.Date(2026, 2, 17, 12, 0, 0, 0, time.UTC)
	ok := func(finishedAt time.Time) *tomteActivity {
		return &tomteActivity{Outcome: tomteOutcomeSuccess, Chip: "done", FinishedAt: finishedAt}
	}
	fail := func(finishedAt time.Time) *tomteActivity {
		return &tomteActivity{Outcome: tomteOutcomeFailure, Chip: "exit 2", FinishedAt: finishedAt}
	}
	cases := []struct {
		name       string
		f          tomteMoodFacts
		mood, chip string
	}{
		{
			"fresh success stays done",
			tomteMoodFacts{Last: ok(base.Add(-5 * time.Minute)), Now: base},
			"done", "done",
		},
		{
			"stale success falls asleep",
			tomteMoodFacts{Last: ok(base.Add(-16 * time.Minute)), Now: base},
			"asleep", "idle",
		},
		{
			"stale paused success falls asleep paused",
			tomteMoodFacts{Paused: true, Last: ok(base.Add(-8 * time.Hour)), Now: base},
			"asleep", "paused",
		},
		{
			"legacy success without FinishedAt stays done",
			tomteMoodFacts{Last: ok(time.Time{})},
			"done", "done",
		},
		{
			"stale failure never auto-sleeps",
			tomteMoodFacts{Last: fail(base.Add(-2 * time.Hour)), Now: base},
			"unwell", "exit 2",
		},
		{
			"needs_you never auto-sleeps",
			tomteMoodFacts{PendingHolds: 1, Last: ok(base.Add(-2 * time.Hour)), Now: base},
			"needs_you", "1 hold",
		},
	}
	for _, c := range cases {
		mood, chip := deriveTomteMood(c.f)
		if mood != c.mood || chip != c.chip {
			t.Errorf("%s: got %s/%q, want %s/%q", c.name, mood, chip, c.mood, c.chip)
		}
	}
}

func setTurn(t *testing.T, h *tomteHarness, threadID, state, stop, start, finish string) storepkg.Turn {
	t.Helper()
	turn, err := h.srv.store.CreateTurn(storepkg.Turn{ThreadID: threadID, State: "running", AccessMode: modeManaged})
	if err != nil {
		t.Fatal(err)
	}
	turn.State = state
	turn.StartedAt = start
	turn.FinishedAt = &finish
	if stop != "" {
		turn.StopReason = &stop
	}
	if err := h.srv.store.UpdateTurn(turn); err != nil {
		t.Fatal(err)
	}
	return turn
}

func setLoop(t *testing.T, h *tomteHarness, threadID, status, verify, reason string, iter int, created, finished string, iterSummaries ...string) storepkg.LoopRun {
	t.Helper()
	run, err := h.srv.store.CreateLoopRun(storepkg.LoopRun{ThreadID: threadID, Kind: "verify-until-green", Status: status, VerifyCommand: verify, MaxIterations: 3, CreatedAt: created, StartedAt: &created})
	if err != nil {
		t.Fatal(err)
	}
	var fin *string
	if finished != "" {
		fin = &finished
	}
	if err := h.srv.store.UpdateLoopRun(run.ID, status, iter, reason, fin); err != nil {
		t.Fatal(err)
	}
	for i, sum := range iterSummaries {
		if err := h.srv.store.AppendLoopIteration(storepkg.LoopIteration{LoopID: run.ID, Iteration: i + 1, Phase: "check", Summary: sum}); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := h.srv.store.GetLoopRun(run.ID)
	return got
}

func TestTomteMoodFromServerState(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{"name": "Mood", "role": "Tester"})
	id, tid := str(tm, "id"), str(tm, "thread_id")
	mood := func() (string, string) {
		t.Helper()
		v := h.view(id)
		return str(v, "mood"), str(v, "evidence_chip")
	}
	expect := func(step, wantMood, wantChip string) {
		t.Helper()
		if m, c := mood(); m != wantMood || c != wantChip {
			t.Fatalf("%s: mood = %s/%q, want %s/%q", step, m, c, wantMood, wantChip)
		}
	}
	t0 := time.Now().UTC().Add(-2 * time.Minute)
	ts := func(min int) string { return t0.Add(time.Duration(min) * time.Minute).Format(time.RFC3339) }

	// asleep.
	expect("fresh", "asleep", "idle")
	h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/pause", nil)
	expect("paused", "asleep", "paused")
	h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/wake", nil)

	// done: a finished turn.
	setTurn(t, h, tid, "finished", "", ts(1), ts(2))
	expect("finished turn", "done", "done")
	if v := h.view(id); str(v, "last_run_at") != ts(1) {
		t.Fatalf("last_run_at = %v, want %s", v["last_run_at"], ts(1))
	}

	// unwell: a newer turn that errored outranks the older success...
	setTurn(t, h, tid, "error", "", ts(3), ts(4))
	expect("errored turn after success", "unwell", "failed")
	// ...an abnormal stop is a failure even though the turn "finished"...
	setTurn(t, h, tid, "finished", "max_turns_reached", ts(5), ts(6))
	expect("abnormal stop", "unwell", "max_turns_reached")
	// ...and a newer clean turn clears it.
	setTurn(t, h, tid, "finished", "", ts(7), ts(8))
	expect("clean turn after failure", "done", "done")
	// A turn the operator stopped is at rest, not done.
	setTurn(t, h, tid, "stopped", "", ts(9), ts(10))
	expect("stopped turn", "asleep", "idle")

	// Loops: a verified loop is done on a recorded exit 0.
	l1 := setLoop(t, h, tid, "completed", "go test ./...", "", 2, ts(11), ts(12), "failed (exit 1)", "passed (exit 0)")
	expect("verified loop", "done", "exit 0")
	// A failed loop reports its exit code from the iteration log.
	setLoop(t, h, tid, "failed", "go test ./...", "", 3, ts(13), ts(14), "failed (exit 2)")
	expect("failed loop", "unwell", "exit 2")
	// ...or from the circuit breaker's reason.
	setLoop(t, h, tid, "failed", "go test ./...", "circuit breaker: identical failure repeated 3 times (exit 7)", 3, ts(15), ts(16))
	expect("circuit broken loop", "unwell", "exit 7")
	setLoop(t, h, tid, "exhausted", "go test ./...", "", 3, ts(17), ts(18))
	expect("exhausted loop", "unwell", "exhausted")
	// A newer turn after the failed loop is the latest activity.
	setTurn(t, h, tid, "finished", "", ts(19), ts(20))
	expect("turn after failed loop", "done", "done")
	_ = l1

	// working: a live session...
	h.srv.hostMu.Lock()
	h.srv.runningByThread[tid] = "ses_fake"
	h.srv.hostMu.Unlock()
	expect("live session", "working", "running")
	// ...and an active loop shows its iteration.
	setLoop(t, h, tid, "running", "go test", "", 2, ts(21), "")
	v := h.view(id)
	if str(v, "mood") != "working" || str(v, "evidence_chip") != "loop #2/3" || obj(v, "active_loop") == nil || str(obj(v, "active_loop"), "status") != "running" {
		t.Fatalf("active loop view = %v", v)
	}

	// needs_you beats working: a pending hold, then a question as well.
	if _, err := h.srv.store.RegisterDecision(storepkg.DecisionRecord{ThreadID: tid, SessionID: "ses_fake", Mode: modeManaged, Tool: "exec", Args: map[string]any{"command": "make"}, Tier: tierHeld, Rule: ruleExecDefault, Reason: "hold"}); err != nil {
		t.Fatal(err)
	}
	expect("hold while working", "needs_you", "1 hold")
	if _, err := h.srv.store.CreateUserQuestion(storepkg.UserQuestion{ThreadID: tid, SessionID: "ses_fake", QuestionsJSON: `[{"question":"?"}]`, ExpiresAt: ts(999)}); err != nil {
		t.Fatal(err)
	}
	expect("hold and question", "needs_you", "1 hold · 1 question")
	v = h.view(id)
	if num(v, "pending_holds") != 1 || num(v, "pending_questions") != 1 {
		t.Fatalf("counts = %v", v)
	}
	// The detail carries the held record and the question.
	_, detail := h.obj(http.MethodGet, "/api/v1/tomtes/"+id, nil)
	if len(detail["held"].([]any)) != 1 || len(detail["questions"].([]any)) != 1 {
		t.Fatalf("detail held/questions = %v / %v", detail["held"], detail["questions"])
	}
	// Journal: newest first, capped, with the loop and turn kinds present.
	journal := detail["journal"].([]any)
	if len(journal) == 0 || len(journal) > 50 {
		t.Fatalf("journal length = %d", len(journal))
	}
	kinds := map[string]bool{}
	prev := "\xff"
	for _, e := range journal {
		m := e.(map[string]any)
		kinds[str(m, "kind")] = true
		if c := str(m, "created_at"); c > prev {
			t.Fatalf("journal not newest-first: %s after %s", c, prev)
		} else {
			prev = c
		}
	}
	if !kinds["loop"] || !kinds["turn"] {
		t.Fatalf("journal kinds = %v", kinds)
	}
}

func TestTomteJournalCapAndExitCode(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{"name": "J", "role": "r"})
	tid := str(tm, "thread_id")
	base := time.Now().UTC().Add(-3 * time.Hour)
	for i := 0; i < 60; i++ {
		at := base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)
		setTurn(t, h, tid, "finished", "", at, at)
	}
	run := setLoop(t, h, tid, "failed", "make test", "", 1, base.Add(2*time.Hour).Format(time.RFC3339), base.Add(2*time.Hour).Format(time.RFC3339), "failed (exit 3)")
	_, detail := h.obj(http.MethodGet, "/api/v1/tomtes/"+str(tm, "id"), nil)
	journal := detail["journal"].([]any)
	if len(journal) != 50 {
		t.Fatalf("journal length = %d, want the 50 cap", len(journal))
	}
	first := journal[0].(map[string]any)
	if str(first, "id") != run.ID || str(first, "kind") != "loop" || num(first, "exit_code") != 3 || str(first, "evidence_chip") != "exit 3" {
		t.Fatalf("newest entry = %v", first)
	}
}

// TestTomteDetailQuestionWireFormat pins the live crash fix: the detail view
// must emit each pending UserQuestion through the shared UserQuestionView wire
// shape (parsed `questions: QuestionItem[]`, never the raw `questions_json`
// string), matching GET /threads/{id}/questions, so web's QuestionCard can
// iterate question.questions. Regression: the raw storepkg.UserQuestion shape
// made QuestionCard crash the whole tree with
// "TypeError: question.questions is not iterable".
func TestTomteDetailQuestionWireFormat(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{"name": "Wire", "role": "r"})
	tid := str(tm, "thread_id")
	exp := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)
	if _, err := h.srv.store.CreateUserQuestion(storepkg.UserQuestion{
		ThreadID: tid, SessionID: "ses_wire", QuestionsJSON: `[{"id":"q1","header":"Pick","question":"Which fix?","options":[{"label":"a","description":"first"},{"label":"b"}]}]`,
		ExpiresAt: exp,
	}); err != nil {
		t.Fatal(err)
	}

	code, raw := h.call(http.MethodGet, "/api/v1/tomtes/"+str(tm, "id"), nil)
	if code != http.StatusOK {
		t.Fatalf("detail status = %d", code)
	}
	// The raw wire body must carry parsed questions and never leak the raw column.
	if strings.Contains(string(raw), "questions_json") {
		t.Fatalf("detail leaks raw questions_json: %s", raw)
	}
	var detail map[string]any
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatal(err)
	}
	qs, ok := detail["questions"].([]any)
	if !ok || len(qs) != 1 {
		t.Fatalf("questions = %v, want exactly one entry", detail["questions"])
	}
	q := qs[0].(map[string]any)
	if str(q, "thread_id") != tid || str(q, "session_id") != "ses_wire" || str(q, "status") != "pending" || str(q, "expires_at") != exp {
		t.Fatalf("question envelope = %v", q)
	}
	parsed, ok := q["questions"].([]any)
	if !ok || len(parsed) != 1 {
		t.Fatalf("question.questions = %v, want a parsed array of one item", q["questions"])
	}
	item := parsed[0].(map[string]any)
	if str(item, "id") != "q1" || str(item, "header") != "Pick" || str(item, "question") != "Which fix?" {
		t.Fatalf("parsed question item = %v", item)
	}
	opts, ok := item["options"].([]any)
	if !ok || len(opts) != 2 || str(opts[0].(map[string]any), "label") != "a" {
		t.Fatalf("parsed options = %v", item["options"])
	}
}

// TestTomteDetailSecretRequests pins that the detail view (and tomte_get)
// carries the Tomte's secret requests, always as an array — never null.
func TestTomteDetailSecretRequests(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{"name": "Secret", "role": "r"})
	id := str(tm, "id")
	tid := str(tm, "thread_id")

	// Empty by default serializes as [], not null.
	code, raw := h.call(http.MethodGet, "/api/v1/tomtes/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("detail status = %d", code)
	}
	var detail map[string]any
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatal(err)
	}
	srs, ok := detail["secret_requests"].([]any)
	if !ok {
		t.Fatalf("secret_requests missing or null: %s", raw)
	}
	if len(srs) != 0 {
		t.Fatalf("secret_requests = %v, want empty", srs)
	}

	// A pending card shows up when there is one.
	if _, _, err := h.srv.store.CreateSecretRequest(storepkg.SecretRequest{
		ThreadID: tid, Label: "Vault token", Reason: "test", ExpiresAt: "2999-01-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	code, raw = h.call(http.MethodGet, "/api/v1/tomtes/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("detail status = %d", code)
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatal(err)
	}
	srs, ok = detail["secret_requests"].([]any)
	if !ok || len(srs) != 1 {
		t.Fatalf("secret_requests = %v, want one entry", detail["secret_requests"])
	}
	if str(srs[0].(map[string]any), "label") != "Vault token" {
		t.Fatalf("secret request = %v", srs[0])
	}
}

// --- pause / wake / run -------------------------------------------------------

func TestTomtePauseWakeAndSchedule(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{
		"name": "Sched", "role": "r", "loop_preset": "audit",
		"schedule": map[string]any{"type": "interval", "every_ms": 3600000},
	})
	id := str(tm, "id")
	sid := str(tm, "schedule_id")
	if sid == "" || str(tm, "schedule_summary") != "every 1h0m0s" {
		t.Fatalf("schedule on create: id=%q summary=%v", sid, tm["schedule_summary"])
	}
	task, ok := h.srv.store.GetScheduledTask(sid)
	if !ok || !task.Enabled || task.BoundThreadID == nil || *task.BoundThreadID != str(tm, "thread_id") || !strings.Contains(task.Prompt, "Audit read-only") {
		t.Fatalf("scheduled task = %+v ok=%v", task, ok)
	}
	if h.srv.isTomtePausedForSchedule(sid) {
		t.Fatal("a running tomte's schedule reads as paused")
	}

	code, paused := h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/pause", nil)
	if code != http.StatusOK || paused["paused"] != true || str(paused, "evidence_chip") != "paused" {
		t.Fatalf("pause = %d %v", code, paused)
	}
	if task, _ = h.srv.store.GetScheduledTask(sid); task.Enabled || task.NextRunAt != nil {
		t.Fatalf("pause left the schedule firing: %+v", task)
	}
	if !h.srv.isTomtePausedForSchedule(sid) || h.srv.isTomtePausedForSchedule("st_other") || h.srv.isTomtePausedForSchedule("") {
		t.Fatal("isTomtePausedForSchedule is wrong for a paused tomte")
	}

	code, woken := h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/wake", nil)
	if code != http.StatusOK || woken["paused"] != false {
		t.Fatalf("wake = %d %v", code, woken)
	}
	if task, _ = h.srv.store.GetScheduledTask(sid); !task.Enabled || task.NextRunAt == nil {
		t.Fatalf("wake did not re-enable the schedule: %+v", task)
	}
	if h.srv.isTomtePausedForSchedule(sid) {
		t.Fatal("a woken tomte's schedule still reads as paused")
	}

	// PATCH the schedule: replaced in place; null removes the task.
	code, p := h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"schedule": map[string]any{"type": "fixed_time", "time_of_day": "06:00", "weekdays": []int{1, 2, 3}}})
	if code != http.StatusOK || str(p, "schedule_id") != sid || str(p, "schedule_summary") != "at 06:00 Mon,Tue,Wed" {
		t.Fatalf("patch schedule = %d %v", code, p)
	}
	// Multi-time PATCH: times_of_day is sorted/deduped and summarized joined.
	code, p = h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"schedule": map[string]any{"type": "fixed_time", "times_of_day": []string{"16:00", "07:30", "07:30"}, "weekdays": []int{0, 6}}})
	if code != http.StatusOK || str(p, "schedule_summary") != "at 07:30, 16:00 Sun,Sat" {
		t.Fatalf("multi-time patch = %d %v", code, p)
	}
	task, ok = h.srv.store.GetScheduledTask(sid)
	if !ok {
		t.Fatal("multi-time task vanished")
	}
	mspec, err := parseScheduleSpec(task.ScheduleJSON, 1)
	if err != nil || strings.Join(mspec.TimesOfDay, ",") != "07:30,16:00" || mspec.TimeOfDay != "07:30" {
		t.Fatalf("stored multi-time spec = %+v (%v)", mspec, err)
	}
	code, p = h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"schedule": nil})
	if code != http.StatusOK || p["schedule_id"] != nil || p["schedule_summary"] != nil {
		t.Fatalf("patch schedule null = %d %v", code, p)
	}
	if _, ok := h.srv.store.GetScheduledTask(sid); ok {
		t.Fatal("removing the schedule left the task behind")
	}

	// Delete removes a schedule that is still linked.
	tm2 := h.createTomte(map[string]any{"name": "Gone", "role": "r", "schedule": map[string]any{"type": "interval", "every_ms": 3600000}})
	sid2 := str(tm2, "schedule_id")
	if code, _ := h.call(http.MethodDelete, "/api/v1/tomtes/"+str(tm2, "id"), nil); code != http.StatusNoContent {
		t.Fatalf("delete = %d", code)
	}
	if _, ok := h.srv.store.GetScheduledTask(sid2); ok {
		t.Fatal("deleting the tomte left its scheduled task firing")
	}

	// Created paused: the schedule starts disabled.
	tm3 := h.createTomte(map[string]any{"name": "Dozing", "role": "r", "paused": true, "schedule": map[string]any{"type": "interval", "every_ms": 3600000}})
	if task, _ := h.srv.store.GetScheduledTask(str(tm3, "schedule_id")); task.Enabled {
		t.Fatal("a tomte created paused got an enabled schedule")
	}
}

func TestTomteRunRefusals(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{"name": "Runner", "role": "r"})
	id, tid := str(tm, "id"), str(tm, "thread_id")
	turnsBefore := len(h.srv.store.ListTurns(tid))

	// Paused: 409 with the wake hint, and no turn was started.
	h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/pause", nil)
	code, body := h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/run", nil)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "tomte is paused: wake before running") {
		t.Fatalf("run while paused = %d %v", code, body)
	}
	h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/wake", nil)

	// A session is already running on the thread.
	h.srv.hostMu.Lock()
	h.srv.runningByThread[tid] = "ses_busy"
	h.srv.hostMu.Unlock()
	if code, body := h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/run", nil); code != http.StatusConflict {
		t.Fatalf("run while a session is running = %d %v", code, body)
	}
	h.srv.hostMu.Lock()
	delete(h.srv.runningByThread, tid)
	h.srv.hostMu.Unlock()

	// A loop is active.
	setLoop(t, h, tid, "running", "make", "", 1, time.Now().UTC().Format(time.RFC3339), "")
	if code, body := h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/run", nil); code != http.StatusConflict || !strings.Contains(str(body, "error"), "active loop") {
		t.Fatalf("run while a loop is active = %d %v", code, body)
	}

	// A start already in flight (the double-click guard) is a 409 too.
	runs, _ := h.srv.store.ListLoopRuns(tid, 0)
	fin := nowRFC3339()
	_ = h.srv.store.UpdateLoopRun(runs[0].ID, "cancelled", 1, "test", &fin)
	key := h.srv.serverID + ":" + id
	tomteStarts.Store(key, struct{}{})
	code, body = h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/run", nil)
	tomteStarts.Delete(key)
	if code != http.StatusConflict || !strings.Contains(str(body, "error"), "already starting") {
		t.Fatalf("run while a start is in flight = %d %v", code, body)
	}

	if code, _ := h.obj(http.MethodPost, "/api/v1/tomtes/tomte_nope/run", nil); code != http.StatusNotFound {
		t.Fatalf("run missing = %d, want 404", code)
	}
	// Absence of side effect: none of the refusals recorded a turn.
	if n := len(h.srv.store.ListTurns(tid)); n != turnsBefore {
		t.Fatalf("refused runs left %d turns", n-turnsBefore)
	}
}

func TestTomteRunStartsARound(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "round complete"})
	h := newTomteHarness(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	tm := h.createTomte(map[string]any{"name": "Nisse", "role": "Farmhand", "loop_preset": "verify-fix"})
	id, tid := str(tm, "id"), str(tm, "thread_id")

	code, body := h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/run", nil)
	if code != http.StatusAccepted || str(body, "session_id") == "" || obj(body, "tomte") == nil {
		t.Fatalf("run = %d %v", code, body)
	}
	waitTerminal(t, h.testServer, str(body, "session_id"))
	// The round ran on the tomte's own thread, as a durable turn, and the
	// mood now reads the server-recorded finish.
	msgs := h.srv.store.ListMessages(tid)
	if len(msgs) != 2 || msgs[0].Role != "user" || !strings.HasPrefix(msgs[0].Text, "Begin your round.") || msgs[1].Text != "round complete" {
		t.Fatalf("transcript = %+v", msgs)
	}
	if v := h.view(id); str(v, "mood") != "done" || str(v, "evidence_chip") != "done" {
		t.Fatalf("mood after the round = %v/%v", v["mood"], v["evidence_chip"])
	}

	// A custom prompt replaces the round prompt.
	stub2 := newStubModel(t, 0, scriptedReply{content: "ok"})
	h2 := newTomteHarness(t, func(c *Config) { c.InferenceURL = stub2.base(); c.InferenceAPIKey = "k" })
	tm2 := h2.createTomte(map[string]any{"name": "N", "role": "r"})
	code, body = h2.obj(http.MethodPost, "/api/v1/tomtes/"+str(tm2, "id")+"/run", map[string]any{"prompt": "check the logs"})
	if code != http.StatusAccepted {
		t.Fatalf("run with prompt = %d %v", code, body)
	}
	waitTerminal(t, h2.testServer, str(body, "session_id"))
	if msgs := h2.srv.store.ListMessages(str(tm2, "thread_id")); len(msgs) == 0 || msgs[0].Text != "check the logs" {
		t.Fatalf("custom prompt transcript = %+v", msgs)
	}
}

// --- escalate -----------------------------------------------------------------

func TestTomteEscalate(t *testing.T) {
	h := newTomteHarness(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	pid := str(proj, "id")
	tm := h.createTomte(map[string]any{"name": "Vard", "role": "Watch", "project_ids": []string{pid}})
	id, tid := str(tm, "id"), str(tm, "thread_id")
	// Evidence the brief must carry: a failed turn and a pending hold.
	now := time.Now().UTC()
	setTurn(t, h, tid, "finished", "tool_errors_exhausted", now.Add(-time.Minute).Format(time.RFC3339), now.Format(time.RFC3339))
	if _, err := h.srv.store.RegisterDecision(storepkg.DecisionRecord{ThreadID: tid, SessionID: "s", Mode: modeManaged, Tool: "exec", Args: map[string]any{"command": "make deploy"}, Tier: tierHeld, Rule: ruleExecDefault, Reason: "deploy needs a look"}); err != nil {
		t.Fatal(err)
	}

	code, body := h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/escalate", map[string]any{"note": "auth looks wrong", "title": "Auth drift"})
	if code != http.StatusCreated {
		t.Fatalf("escalate = %d %v", code, body)
	}
	thread := obj(body, "thread")
	newID := str(thread, "id")
	if str(body, "project_id") != pid || str(body, "url_hash") != "#thread/"+newID {
		t.Fatalf("escalate body = %v", body)
	}
	got, ok := h.srv.store.GetThread(newID)
	if !ok || got.Kind != storepkg.ThreadKindProject || got.ProjectID != pid || got.Title != "Auth drift" ||
		got.SourceThreadID == nil || *got.SourceThreadID != tid {
		t.Fatalf("escalation thread = %+v ok=%v", got, ok)
	}
	msgs := h.srv.store.ListMessages(newID)
	if len(msgs) != 1 || msgs[0].Role != "user" {
		t.Fatalf("seeded transcript = %+v", msgs)
	}
	for _, want := range []string{"Vard — Watch", "needs_you", "1 hold", "auth looks wrong", tid, "deploy needs a look", "tool_errors_exhausted"} {
		if !strings.Contains(msgs[0].Text, want) {
			t.Errorf("brief is missing %q:\n%s", want, msgs[0].Text)
		}
	}
	// The seed is a finished turn: the thread is idle and the next prompt starts cleanly.
	if turns := h.srv.store.ListTurns(newID); len(turns) != 1 || turns[0].State != "finished" || turns[0].FinishedAt == nil {
		t.Fatalf("seed turns = %+v", turns)
	}
	if _, running := h.srv.runningSession(newID); running {
		t.Fatal("escalation started a session")
	}
	// The escalation is in the tomte's journal.
	_, detail := h.obj(http.MethodGet, "/api/v1/tomtes/"+id, nil)
	foundEsc := false
	for _, e := range detail["journal"].([]any) {
		if m := e.(map[string]any); str(m, "kind") == "escalation" && str(m, "id") == newID {
			foundEsc = true
		}
	}
	if !foundEsc {
		t.Fatalf("journal lacks the escalation: %v", detail["journal"])
	}

	// Defaults: with no project_id/title the first assigned project and a derived title.
	code, body = h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/escalate", nil)
	if code != http.StatusCreated || str(body, "project_id") != pid || !strings.HasPrefix(str(obj(body, "thread"), "title"), "Vard") {
		t.Fatalf("default escalate = %d %v", code, body)
	}

	// Refusals leave no thread behind.
	bare := h.createTomte(map[string]any{"name": "Bare", "role": "r"})
	before := len(h.srv.store.ListThreads(pid))
	for name, tc := range map[string]struct {
		id   string
		body map[string]any
		want int
	}{
		"no project at all": {str(bare, "id"), nil, http.StatusBadRequest},
		"chat scratch":      {id, map[string]any{"project_id": "__chat__"}, http.StatusBadRequest},
		"unknown project":   {id, map[string]any{"project_id": "p_nope"}, http.StatusNotFound},
		"unknown tomte":     {"tomte_nope", nil, http.StatusNotFound},
		"multiline title":   {id, map[string]any{"title": "a\nb"}, http.StatusBadRequest},
	} {
		if code, b := h.obj(http.MethodPost, "/api/v1/tomtes/"+tc.id+"/escalate", tc.body); code != tc.want {
			t.Errorf("%s: status = %d, want %d (%v)", name, code, tc.want, b)
		}
	}
	if after := len(h.srv.store.ListThreads(pid)); after != before {
		t.Errorf("refused escalations left %d threads", after-before)
	}
}

// --- soul prefix --------------------------------------------------------------

func TestTomtePromptPrefix(t *testing.T) {
	h := newTomteHarness(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	tm := h.createTomte(map[string]any{
		"name": "Nisse", "role": "Morning Farmhand", "autonomy_level": "chores",
		"soul_md": "Keep the farm in order.", "project_ids": []string{str(proj, "id")},
	})
	prefix := h.srv.tomtePromptPrefix(str(tm, "thread_id"))
	for _, want := range []string{"Nisse", "Morning Farmhand", "chores", "standard", repo, "Keep the farm in order.", "enforced by the Workbench server"} {
		if !strings.Contains(prefix, want) {
			t.Errorf("prefix is missing %q:\n%s", want, prefix)
		}
	}
	// Not a tomte's thread: nothing is injected.
	plain := h.createThread(str(proj, "id"), nil)
	if got := h.srv.tomtePromptPrefix(str(plain, "id")); got != "" {
		t.Errorf("prefix for an ordinary thread = %q, want empty", got)
	}
	if got := h.srv.tomtePromptPrefix("th_nope"); got != "" {
		t.Errorf("prefix for an unknown thread = %q, want empty", got)
	}

	// The soul is bounded at 16 KiB, loudly, on a rune boundary.
	big := h.createTomte(map[string]any{"name": "Big", "role": "r", "soul_md": strings.Repeat("é", 20000)})
	p := h.srv.tomtePromptPrefix(str(big, "thread_id"))
	if !strings.Contains(p, "[soul truncated at 16 KiB]") || len(p) > tomtePromptPrefixSoulMax+2048 {
		t.Fatalf("oversized soul prefix: %d bytes, truncated marker %v", len(p), strings.Contains(p, "[soul truncated"))
	}
	if !strings.HasSuffix(strings.TrimSpace(p), "[soul truncated at 16 KiB]") || strings.ContainsRune(p, '\uFFFD') {
		t.Fatal("soul was cut mid-rune")
	}
	// Past the store bound the create is refused outright.
	if code, _ := h.obj(http.MethodPost, "/api/v1/tomtes", map[string]any{"name": "Huge", "role": "r", "soul_md": strings.Repeat("x", tomteSoulStoreMax+1)}); code != http.StatusBadRequest {
		t.Fatalf("oversized soul create = %d, want 400", code)
	}
}

// --- end to end through the real Handler() ------------------------------------

// tomteE2E issues one request against the server's real mux and decodes the
// JSON object (nil when the body is not one).
func tomteE2E(t *testing.T, srv *Server, method, target string, body any) (int, map[string]any, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, rdr)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w.Code, m, w.Body.Bytes()
}

// TestTomteRoutesWiredEndToEnd drives /api/v1/tomtes CRUD plus pause / wake /
// escalate through s.Handler() — the routes as server.go wires them.
func TestTomteRoutesWiredEndToEnd(t *testing.T) {
	ts := newTestServerWith(t, nil)
	srv := ts.srv
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	pid := str(proj, "id")

	code, _, raw := tomteE2E(t, srv, http.MethodGet, "/api/v1/tomtes", nil)
	if code != http.StatusOK || strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("empty list = %d %q", code, raw)
	}

	code, created, _ := tomteE2E(t, srv, http.MethodPost, "/api/v1/tomtes", map[string]any{
		"name": "Nisse", "role": "Morning Farmhand", "soul_md": "Keep the farm in order.",
		"project_ids": []string{pid}, "loop_preset": "audit",
		"schedule": map[string]any{"type": "interval", "every_ms": 3600000},
	})
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v", code, created)
	}
	id, tid, sid := str(created, "id"), str(created, "thread_id"), str(created, "schedule_id")
	if id == "" || tid == "" || sid == "" {
		t.Fatalf("created tomte lacks ids: %v", created)
	}

	code, _, raw = tomteE2E(t, srv, http.MethodGet, "/api/v1/tomtes", nil)
	var list []map[string]any
	_ = json.Unmarshal(raw, &list)
	if code != http.StatusOK || len(list) != 1 || str(list[0], "id") != id {
		t.Fatalf("list = %d %s", code, raw)
	}
	if code, got, _ := tomteE2E(t, srv, http.MethodGet, "/api/v1/tomtes/"+id, nil); code != http.StatusOK || str(obj(got, "tomte"), "id") != id {
		t.Fatalf("get = %d %v", code, got)
	}
	code, patched, _ := tomteE2E(t, srv, http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"role": "Evening Farmhand"})
	if code != http.StatusOK || str(patched, "role") != "Evening Farmhand" {
		t.Fatalf("patch = %d %v", code, patched)
	}

	// Pause: the schedule stops firing and the guard reports it.
	code, paused, _ := tomteE2E(t, srv, http.MethodPost, "/api/v1/tomtes/"+id+"/pause", nil)
	if code != http.StatusOK || paused["paused"] != true {
		t.Fatalf("pause = %d %v", code, paused)
	}
	if task, _ := srv.store.GetScheduledTask(sid); task.Enabled {
		t.Fatalf("paused tomte's schedule still enabled: %+v", task)
	}
	if !srv.isTomtePausedForSchedule(sid) {
		t.Fatal("isTomtePausedForSchedule = false for a paused tomte")
	}
	code, woken, _ := tomteE2E(t, srv, http.MethodPost, "/api/v1/tomtes/"+id+"/wake", nil)
	if code != http.StatusOK || woken["paused"] != false {
		t.Fatalf("wake = %d %v", code, woken)
	}
	if task, _ := srv.store.GetScheduledTask(sid); !task.Enabled || task.NextRunAt == nil {
		t.Fatalf("woken tomte's schedule not re-enabled: %+v", task)
	}

	// Escalate into the assigned project: a new project thread, linked back.
	code, esc, _ := tomteE2E(t, srv, http.MethodPost, "/api/v1/tomtes/"+id+"/escalate", map[string]any{"note": "look at this", "title": "Needs a human"})
	if code != http.StatusCreated {
		t.Fatalf("escalate = %d %v", code, esc)
	}
	newID := str(obj(esc, "thread"), "id")
	if th, ok := srv.store.GetThread(newID); !ok || th.Kind != storepkg.ThreadKindProject || th.SourceThreadID == nil || *th.SourceThreadID != tid {
		t.Fatalf("escalation thread = %+v ok=%v", th, ok)
	}

	// Unknown ids are 404 on every tomte route.
	for _, r := range [][2]string{
		{http.MethodGet, "/api/v1/tomtes/tomte_nope"}, {http.MethodPatch, "/api/v1/tomtes/tomte_nope"},
		{http.MethodDelete, "/api/v1/tomtes/tomte_nope"}, {http.MethodPost, "/api/v1/tomtes/tomte_nope/pause"},
		{http.MethodPost, "/api/v1/tomtes/tomte_nope/wake"}, {http.MethodPost, "/api/v1/tomtes/tomte_nope/escalate"},
	} {
		if code, _, _ := tomteE2E(t, srv, r[0], r[1], map[string]any{}); code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", r[0], r[1], code)
		}
	}

	// Delete: 204, and the schedule goes with it.
	if code, _, _ := tomteE2E(t, srv, http.MethodDelete, "/api/v1/tomtes/"+id, nil); code != http.StatusNoContent {
		t.Fatalf("delete = %d", code)
	}
	if _, ok := srv.store.GetScheduledTask(sid); ok {
		t.Fatal("deleting the tomte left its schedule behind")
	}
	if code, _, _ := tomteE2E(t, srv, http.MethodGet, "/api/v1/tomtes/"+id, nil); code != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", code)
	}
}

// TestTomteScratchThreadDeleteRefused: a tomte with no project works in
// <dataDir>/tomte-scratch/<id>. Its backing thread is owned by the Tomte, so a
// direct thread delete is refused (409, delete the tomte instead) and the
// scratch folder and its siblings are left untouched (the server never removes
// a Tomte's scratch).
func TestTomteScratchThreadDeleteRefused(t *testing.T) {
	ts := newTestServerWith(t, nil)
	srv := ts.srv
	code, tm, _ := tomteE2E(t, srv, http.MethodPost, "/api/v1/tomtes", map[string]any{"name": "Loner", "role": "r"})
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v", code, tm)
	}
	th, ok := srv.store.GetThread(str(tm, "thread_id"))
	if !ok {
		t.Fatal("backing thread missing")
	}
	want := filepath.Join(ts.dataDir, "tomte-scratch", str(tm, "id"))
	if th.WorktreePath != want {
		t.Fatalf("worktree_path = %q, want %q", th.WorktreePath, want)
	}
	if err := os.WriteFile(filepath.Join(want, "out.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(ts.dataDir, "tomte-scratch", "keep")
	if err := os.MkdirAll(sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	err := srv.deleteThread(context.Background(), th.ID)
	if _, ok := err.(errConflict); !ok {
		t.Fatalf("deleteThread on a tomte's thread = %v, want errConflict", err)
	}
	if _, err := os.Stat(filepath.Join(want, "out.txt")); err != nil {
		t.Fatalf("a refused delete removed the tomte scratch: %v", err)
	}
	if _, ok := srv.store.GetThread(th.ID); !ok {
		t.Fatal("a refused delete removed the thread")
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("a sibling scratch dir was removed: %v", err)
	}
}

// TestApplyTomteSoul: a tomte's soul rides on the harness-bound prompt only;
// it never reaches the operator's stored message, and a resumed plugin session
// (which remembers the first turn) is not double-injected.
func TestApplyTomteSoul(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{"name": "Nisse", "role": "Farmhand", "soul_md": "Keep the farm in order."})
	tid := str(tm, "thread_id")
	prefix := h.srv.tomtePromptPrefix(tid)
	if prefix == "" {
		t.Fatal("no prefix for a tomte thread")
	}

	spec := harness.TurnSpec{ThreadID: tid, Prompt: "Begin your round."}
	h.srv.applyTomteSoul(&spec, true)
	if spec.Prompt != prefix+"\n\nBegin your round." {
		t.Fatalf("native prompt = %q", spec.Prompt)
	}
	// Applied to a fresh spec each turn: the same input yields the same output
	// (idempotent per turn — nothing accumulates in server state).
	spec2 := harness.TurnSpec{ThreadID: tid, Prompt: "Begin your round."}
	h.srv.applyTomteSoul(&spec2, true)
	if spec2.Prompt != spec.Prompt {
		t.Fatal("two turns got different prompts")
	}

	// Plugin harness: first turn gets it, a resumed session does not.
	first := harness.TurnSpec{ThreadID: tid, Prompt: "hi"}
	h.srv.applyTomteSoul(&first, false)
	if !strings.HasPrefix(first.Prompt, prefix) {
		t.Fatalf("plugin first turn lacks the soul: %q", first.Prompt)
	}
	resumed := harness.TurnSpec{ThreadID: tid, Prompt: "hi", ResumeRef: "sess-1"}
	h.srv.applyTomteSoul(&resumed, false)
	if resumed.Prompt != "hi" {
		t.Fatalf("plugin resumed turn was double-injected: %q", resumed.Prompt)
	}

	// Not a tomte's thread, a child session, or an unknown thread: untouched.
	proj := h.openProject(newCommittedRepo(t), nil)
	plain := h.createThread(str(proj, "id"), nil)
	for name, sp := range map[string]harness.TurnSpec{
		"plain thread": {ThreadID: str(plain, "id"), Prompt: "p"},
		"child":        {ThreadID: tid, Prompt: "p", Child: true},
		"unknown":      {ThreadID: "t_nope", Prompt: "p"},
	} {
		sp := sp
		h.srv.applyTomteSoul(&sp, true)
		if sp.Prompt != "p" {
			t.Errorf("%s: prompt changed to %q", name, sp.Prompt)
		}
	}
}

// TestSchedulerSkipsPausedTomte: if a paused tomte's schedule row is somehow
// due (re-enabled behind its back), the scheduler claims the tick — so
// next_run_at advances and it cannot spin — but records a skipped run and
// starts NO turn.
func TestSchedulerSkipsPausedTomte(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{
		"name": "Dozer", "role": "r", "loop_preset": "audit",
		"schedule": map[string]any{"type": "interval", "every_ms": 3600000},
	})
	id, tid, sid := str(tm, "id"), str(tm, "thread_id"), str(tm, "schedule_id")
	if code, _ := h.call(http.MethodPost, "/api/v1/tomtes/"+id+"/pause", nil); code != http.StatusOK {
		t.Fatalf("pause = %d", code)
	}
	// Force the row due and enabled again while the tomte stays paused.
	task, ok := h.srv.store.GetScheduledTask(sid)
	if !ok {
		t.Fatal("scheduled task missing")
	}
	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	task.Enabled = true
	task.NextRunAt = &past
	if _, err := h.srv.store.UpdateScheduledTask(task); err != nil {
		t.Fatalf("UpdateScheduledTask: %v", err)
	}
	turnsBefore := len(h.srv.store.ListTurns(tid))

	h.srv.processDueScheduledTasks(context.Background())

	runs := h.srv.store.ListScheduledTaskRuns(sid, 10)
	if len(runs) != 1 || runs[0].State != storepkg.ScheduleRunSkipped || runs[0].Error == nil || !strings.Contains(*runs[0].Error, "paused") {
		t.Fatalf("runs = %+v, want one skipped run naming the pause", runs)
	}
	after, _ := h.srv.store.GetScheduledTask(sid)
	if after.NextRunAt == nil || *after.NextRunAt <= past {
		t.Fatalf("next_run_at not advanced: %v (was %s)", after.NextRunAt, past)
	}
	if n := len(h.srv.store.ListTurns(tid)); n != turnsBefore {
		t.Fatalf("a paused tomte started a turn (%d -> %d)", turnsBefore, n)
	}
	if _, running := h.srv.runningSession(tid); running {
		t.Fatal("a paused tomte has a running session")
	}
	// A second pass in the same window does nothing more.
	h.srv.processDueScheduledTasks(context.Background())
	if n := len(h.srv.store.ListScheduledTaskRuns(sid, 10)); n != 1 {
		t.Fatalf("second pass added runs: %d", n)
	}
}

// TestTomteGuardOnlyForPaused is the control: an awake tomte's schedule
// is NOT reported paused by the guard.
func TestTomteGuardOnlyForPaused(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{"name": "Awake", "role": "r", "schedule": map[string]any{"type": "interval", "every_ms": 3600000}})
	if h.srv.isTomtePausedForSchedule(str(tm, "schedule_id")) {
		t.Fatal("an awake tomte's schedule reads as paused")
	}
}

// --- Wave 4 hardening ------------------------------------------------------------

// tomteScopedPolicy builds a store-less tiered policy for a Tomte session.
func tomteScopedPolicy(mode string, scope *tomtePolicyScope) *tieredPolicy {
	p := newTieredPolicy(nil, "th_self", "s1", mode, "/ws", nil, nil, nil)
	p.setTomteScope(scope)
	return p
}

// classifyScoped is the classification Decide performs (tier table, then the
// Tomte scope), without registering a hold.
func classifyScoped(p *tieredPolicy, tool string, args map[string]any) (tier, rule, reason string) {
	e := agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: tool, Args: args}
	tier, rule, reason = p.classifyEffect(e)
	return p.applyTomteScope(e, tier, rule, reason)
}

// TestTomteScopeHoldsOwnScheduleAndForeignProjects pins 4A-P1-3: even a
// trusted (unmanaged) Tomte may not touch its own schedule, or target a
// project outside its assigned ones, without the operator — and the scope
// never weakens an existing hold or denial.
func TestTomteScopeHoldsOwnScheduleAndForeignProjects(t *testing.T) {
	threadProject := map[string]string{"th_in": "p_in", "th_out": "p_out", "th_self": "p_in"}
	scope := &tomtePolicyScope{
		TomteID:    "tomte_1",
		ScheduleID: "st_own",
		ProjectIDs: map[string]bool{"p_in": true},
		ThreadProject: func(id string) string {
			return threadProject[id]
		},
	}
	mode, err := tomteAutonomyToAccessMode(storepkg.TomteAutonomyTrusted)
	if err != nil || mode != modeUnmanaged {
		t.Fatalf("trusted -> %q, %v", mode, err)
	}
	p := tomteScopedPolicy(mode, scope)

	// Unscoped control: the same calls are free for plain unmanaged.
	plain := newTieredPolicy(nil, "th_self", "s1", mode, "/ws", nil, nil, nil)
	for tool, args := range map[string]map[string]any{
		updateScheduledTaskToolName: {"scheduledTaskId": "st_own"},
		deleteScheduledTaskToolName: {"scheduledTaskId": "st_own"},
		runScheduledTaskNowToolName: {"taskId": "st_own"},
		promoteToProjectToolName:    {"project_id": "p_out"},
	} {
		if tier, _, _ := classifyScoped(plain, tool, args); tier != tierFree {
			t.Fatalf("control: unmanaged %s = %s, want free", tool, tier)
		}
	}

	// Own schedule -> held, in every arg spelling.
	for _, tool := range []string{updateScheduledTaskToolName, deleteScheduledTaskToolName, runScheduledTaskNowToolName} {
		for _, key := range []string{"task_id", "taskId", "id", "scheduledTaskId"} {
			tier, rule, reason := classifyScoped(p, tool, map[string]any{key: "st_own"})
			if tier != tierHeld || rule != "tomte.schedule.self" || !strings.Contains(reason, "own schedule") {
				t.Errorf("%s(%s=own) = %s/%s, want held/tomte.schedule.self", tool, key, tier, rule)
			}
		}
		// Another schedule is not this Tomte's: unchanged (free at unmanaged).
		if tier, _, _ := classifyScoped(p, tool, map[string]any{"taskId": "st_other"}); tier != tierFree {
			t.Errorf("%s(other schedule) = %s, want free", tool, tier)
		}
	}

	// Outside project -> held; assigned project -> unchanged (free).
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{promoteToProjectToolName, map[string]any{"project_id": "p_out"}},
		{promoteToProjectToolName, map[string]any{"projectId": "p_out"}},
		{threadLaunchToolName, map[string]any{"title": "x", "projectId": "p_out"}},
		{threadSendToolName, map[string]any{"target_thread_id": "th_out", "message": "hi"}},
		{threadSendToolName, map[string]any{"threadId": "th_out", "message": "hi"}},
	} {
		tier, rule, reason := classifyScoped(p, tc.tool, tc.args)
		if tier != tierHeld || rule != "tomte.project.outside_scope" || !strings.Contains(reason, "p_out") {
			t.Errorf("%s %v = %s/%s/%q, want held/tomte.project.outside_scope", tc.tool, tc.args, tier, rule, reason)
		}
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{promoteToProjectToolName, map[string]any{"project_id": "p_in"}},
		{threadLaunchToolName, map[string]any{"title": "x", "projectId": "p_in"}},
		{threadLaunchToolName, map[string]any{"title": "x"}}, // calling thread's project (p_in)
		{threadSendToolName, map[string]any{"target_thread_id": "th_in", "message": "hi"}},
	} {
		if tier, _, _ := classifyScoped(p, tc.tool, tc.args); tier != tierFree {
			t.Errorf("%s %v (assigned project) = %s, want free (per mode)", tc.tool, tc.args, tier)
		}
	}

	// A Tomte with no assigned projects: ANY target project is outside scope.
	empty := tomteScopedPolicy(mode, &tomtePolicyScope{ProjectIDs: map[string]bool{}, ThreadProject: scope.ThreadProject})
	if tier, rule, _ := classifyScoped(empty, promoteToProjectToolName, map[string]any{"project_id": "p_in"}); tier != tierHeld || rule != "tomte.project.outside_scope" {
		t.Errorf("no-project tomte promote = %s/%s, want held/outside_scope", tier, rule)
	}

	// The scope never weakens an existing hold or denial.
	if tier, rule, _ := classifyScoped(p, promoteToProjectToolName, map[string]any{"project_path": "/tmp/x", "project_id": "p_in"}); tier != tierHeld || rule != rulePromotePath {
		t.Errorf("promote by path under scope = %s/%s, want held/%s", tier, rule, rulePromotePath)
	}
	if tier, rule, _ := classifyScoped(p, hostExecToolName, map[string]any{"command": "git push origin main"}); tier != tierHeld || rule != ruleExecPush {
		t.Errorf("git push under scope = %s/%s", tier, rule)
	}
	if tier, rule, _ := classifyScoped(p, hostExecToolName, map[string]any{"command": "mkfs.ext4 /dev/sda1"}); tier != tierDenied || rule != ruleHostExecCatastrophic {
		t.Errorf("catastrophic host_exec under scope = %s/%s", tier, rule)
	}
	std := tomteScopedPolicy(modeStandard, scope)
	if tier, rule, _ := classifyScoped(std, updateScheduledTaskToolName, map[string]any{"taskId": "st_other"}); tier != tierHeld || rule != "schedule.update" {
		t.Errorf("standard update of another schedule = %s/%s, want the original hold", tier, rule)
	}

	// End to end through Decide: the hold is registered with the scope rule
	// (the ctx is already cancelled, so Decide expires it instead of blocking).
	h := newTomteHarness(t, nil)
	dp := newTieredPolicy(h.srv.decisions, "th_self", "s1", mode, "/ws",
		func(string, any) {}, func() string { return "call_1" }, nil)
	dp.setTomteScope(scope)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dec, err := dp.Decide(ctx, agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: deleteScheduledTaskToolName, Args: map[string]any{"scheduledTaskId": "st_own"}})
	if err != nil || dec.Verdict != agentpolicy.VerdictDeny {
		t.Fatalf("Decide = %+v, %v; want a held-then-expired deny", dec, err)
	}
	recs := h.srv.store.ListDecisions("th_self")
	if len(recs) != 1 || recs[0].Rule != "tomte.schedule.self" || recs[0].Tier != tierHeld {
		t.Fatalf("decision records = %+v", recs)
	}
}

// TestSchedulePausedTomteEveryTrigger pins 4A-P1-2: a manual run and the
// startup replay of a pending run both skip a paused Tomte — recorded as
// skipped, with the run event, and no turn or session started.
func TestSchedulePausedTomteEveryTrigger(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{
		"name": "Dozer", "role": "r", "loop_preset": "audit",
		"schedule": map[string]any{"type": "interval", "every_ms": 3600000},
	})
	id, tid, sid := str(tm, "id"), str(tm, "thread_id"), str(tm, "schedule_id")
	if code, _ := h.call(http.MethodPost, "/api/v1/tomtes/"+id+"/pause", nil); code != http.StatusOK {
		t.Fatalf("pause = %d", code)
	}
	turnsBefore := len(h.srv.store.ListTurns(tid))

	run, err := h.srv.runScheduledTaskNow(context.Background(), sid)
	if err != nil {
		t.Fatalf("runScheduledTaskNow: %v", err)
	}
	if run.State != storepkg.ScheduleRunSkipped || run.Error == nil || *run.Error != "tomte is paused" {
		t.Fatalf("manual run = %+v, want skipped: tomte is paused", run)
	}
	stored := h.srv.store.ListScheduledTaskRuns(sid, 10)
	if len(stored) != 1 || stored[0].State != storepkg.ScheduleRunSkipped {
		t.Fatalf("stored runs = %+v", stored)
	}
	skippedEvents := func() int {
		n := 0
		for _, e := range h.srv.store.ListEvents() {
			if strings.HasPrefix(e.Kind, "schedule.run") && strings.Contains(string(e.Payload), "tomte is paused") {
				n++
			}
		}
		return n
	}
	if skippedEvents() == 0 {
		t.Fatal("no skipped schedule-run event was emitted for the manual run")
	}

	// Startup replay: a pending run committed before a crash, paused tomte.
	pend, _, err := h.srv.store.CreateScheduledTaskRun(storepkg.ScheduledTaskRun{
		TaskID: sid, ProjectID: stored[0].ProjectID, Trigger: storepkg.ScheduleTriggerManual,
		DedupeKey: "manual:replay:1", State: storepkg.ScheduleRunPending, RenderedPrompt: "go", CreatedAt: nowRFC3339(),
	})
	if err != nil {
		t.Fatalf("CreateScheduledTaskRun: %v", err)
	}
	dir := h.dataDir
	if err := h.srv.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	h2 := newTestServerWithDir(t, dir)
	deadline := time.Now().Add(5 * time.Second)
	var got storepkg.ScheduledTaskRun
	for time.Now().Before(deadline) {
		for _, r := range h2.srv.store.ListScheduledTaskRuns(sid, 10) {
			if r.ID == pend.ID {
				got = r
			}
		}
		if got.State == storepkg.ScheduleRunSkipped {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got.State != storepkg.ScheduleRunSkipped || got.Error == nil || *got.Error != "tomte is paused" {
		t.Fatalf("replayed run = %+v, want skipped: tomte is paused", got)
	}
	if n := len(h2.srv.store.ListTurns(tid)); n != turnsBefore {
		t.Fatalf("replay of a paused tomte started a turn (%d -> %d)", turnsBefore, n)
	}
	if _, running := h2.srv.runningSession(tid); running {
		t.Fatal("replay of a paused tomte started a session")
	}
}

// TestTomteUpdateResetsHarnessSession pins 4B-P1-2: editing the soul, role or
// autonomy drops the backing thread's ACP session ref (loudly), an unchanged
// edit does not, and an invalid schedule refuses before the thread is touched.
func TestTomteUpdateResetsHarnessSession(t *testing.T) {
	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{"name": "Soulful", "role": "r", "soul_md": "be kind"})
	id, tid := str(tm, "id"), str(tm, "thread_id")
	setRef := func() {
		th, ok := h.srv.store.GetThread(tid)
		if !ok {
			t.Fatal("thread missing")
		}
		ref := "acp-session-1"
		th.HarnessSessionRef = &ref
		if err := h.srv.store.UpdateThread(th); err != nil {
			t.Fatalf("UpdateThread: %v", err)
		}
	}
	ref := func() *string {
		th, _ := h.srv.store.GetThread(tid)
		return th.HarnessSessionRef
	}
	resets := func() int {
		n := 0
		for _, e := range h.srv.store.ListEvents() {
			if e.Kind == "tomte.session_reset" && strings.Contains(string(e.Payload), id) && strings.Contains(string(e.Payload), tid) {
				n++
			}
		}
		return n
	}

	setRef()
	// Same soul: no reset.
	if code, _ := h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"soul_md": "be kind"}); code != http.StatusOK {
		t.Fatalf("patch same soul = %d", code)
	}
	if ref() == nil || resets() != 0 {
		t.Fatalf("an unchanged soul reset the session (ref=%v resets=%d)", ref(), resets())
	}
	// Changed soul: reset.
	if code, _ := h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"soul_md": "be strict"}); code != http.StatusOK {
		t.Fatalf("patch soul = %d", code)
	}
	if ref() != nil || resets() != 1 {
		t.Fatalf("soul edit: ref=%v resets=%d, want nil/1", ref(), resets())
	}
	// Role, then autonomy.
	setRef()
	h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"role": "new role"})
	if ref() != nil || resets() != 2 {
		t.Fatalf("role edit: ref=%v resets=%d, want nil/2", ref(), resets())
	}
	setRef()
	h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"autonomy_level": "chores"})
	if ref() != nil || resets() != 3 {
		t.Fatalf("autonomy edit: ref=%v resets=%d, want nil/3", ref(), resets())
	}
	// A name-only edit is not an instruction change.
	setRef()
	h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"name": "Renamed"})
	if ref() == nil || resets() != 3 {
		t.Fatalf("name edit reset the session: ref=%v resets=%d", ref(), resets())
	}

	// Invalid schedule: 400, and the thread's access mode is untouched.
	before, _ := h.srv.store.GetThread(tid)
	code, body := h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{
		"autonomy_level": "trusted",
		"schedule":       map[string]any{"type": "bogus"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("patch with invalid schedule = %d %v, want 400", code, body)
	}
	after, _ := h.srv.store.GetThread(tid)
	if after.AccessMode != before.AccessMode {
		t.Fatalf("invalid schedule left the thread half-updated: access_mode %s -> %s", before.AccessMode, after.AccessMode)
	}
	if got := h.mustTomte(id); got.AutonomyLevel != "chores" {
		t.Fatalf("invalid schedule changed the tomte: autonomy = %s", got.AutonomyLevel)
	}
}

// TestTomteRunVersusPauseAndDelete pins 4B-P1-3: Run is serialised with
// Pause/Delete, so a deleted Tomte never keeps a live session. Run under
// -race.
func TestTomteRunVersusPauseAndDelete(t *testing.T) {
	for round := 0; round < 4; round++ {
		stub := newStubModel(t, 0, scriptedReply{content: "round complete"})
		h := newTomteHarness(t, func(c *Config) {
			c.InferenceURL = stub.base()
			c.InferenceAPIKey = "test-key"
		})
		tm := h.createTomte(map[string]any{"name": "Racer", "role": "r"})
		id, tid := str(tm, "id"), str(tm, "thread_id")

		var wg sync.WaitGroup
		start := make(chan struct{})
		fire := func(method, path string) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				h.call(method, path, nil)
			}()
		}
		for i := 0; i < 3; i++ {
			fire(http.MethodPost, "/api/v1/tomtes/"+id+"/run")
		}
		fire(http.MethodPost, "/api/v1/tomtes/"+id+"/pause")
		fire(http.MethodDelete, "/api/v1/tomtes/"+id)
		close(start)
		wg.Wait()

		if _, ok := h.srv.store.GetTomte(id); ok {
			t.Fatalf("round %d: tomte survived delete", round)
		}
		th, ok := h.srv.store.GetThread(tid)
		if !ok || th.ArchivedAt == nil {
			t.Fatalf("round %d: backing thread not archived: %+v ok=%v", round, th.ArchivedAt, ok)
		}
		if sid, live := h.srv.runningSession(tid); live {
			t.Fatalf("round %d: deleted tomte still has live session %s", round, sid)
		}
	}
}

func TestTomteRoundPromptPrefixInvariant(t *testing.T) {
	for _, preset := range []string{"", "verify-fix", "audit", "implement-review-fix", "custom-patrol"} {
		prompt := tomteRoundPrompt(storepkg.Tomte{LoopPreset: preset})
		if !strings.HasPrefix(prompt, tomteRoundPromptPrefix) {
			t.Fatalf("preset %q: tomteRoundPrompt = %q, must start with %q", preset, prompt, tomteRoundPromptPrefix)
		}
		if got := classifyMessageOrigin(prompt, true, ""); got != messageOriginRound {
			t.Fatalf("preset %q: classifyMessageOrigin = %q, want %q", preset, got, messageOriginRound)
		}
	}
}

func TestMessagesViewAndJournalOriginClassification(t *testing.T) {
	// Unit-level precedence for classifyMessageOrigin.
	if got := classifyMessageOrigin("[PR Monitor Wake] PR #1 updated", false, messageOriginRound); got != messageOriginPRWake {
		t.Fatalf("pr_wake precedence = %q, want pr_wake", got)
	}
	if got := classifyMessageOrigin("Begin your round. Audit.", false, ""); got != messageOriginRound {
		t.Fatalf("round prefix = %q, want round", got)
	}
	if got := classifyMessageOrigin("Custom prompt", true, messageOriginRound); got != messageOriginRound {
		t.Fatalf("custom firstOfTurn round = %q, want round", got)
	}
	if got := classifyMessageOrigin("Hey Chuck, quick check", false, messageOriginRound); got != messageOriginOperator {
		t.Fatalf("steered operator message in round = %q, want operator", got)
	}
	if got := classifyMessageOrigin("Iteration 1", true, messageOriginLoop); got != messageOriginLoop {
		t.Fatalf("loop firstOfTurn = %q, want loop", got)
	}
	if got := classifyMessageOrigin("Hello there", true, ""); got != messageOriginOperator {
		t.Fatalf("default operator = %q, want operator", got)
	}

	h := newTomteHarness(t, nil)
	tm := h.createTomte(map[string]any{"name": "Chuck", "role": "watch"})
	tomteID := str(tm, "id")
	tid := str(tm, "thread_id")
	th, ok := h.srv.store.GetThread(tid)
	if !ok {
		t.Fatalf("thread %s missing", tid)
	}

	mustSession := func() storepkg.Session {
		ses, err := h.srv.store.CreateSession(storepkg.Session{
			ThreadID: tid,
			Model:    "qwen",
			Mode:     "standard",
			Status:   "finished",
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		return ses
	}
	mustTurn := func(sesID string, startedAt string) storepkg.Turn {
		tr, err := h.srv.store.CreateTurn(storepkg.Turn{
			ThreadID:   tid,
			SessionID:  &sesID,
			EndpointID: "default",
			Model:      "qwen",
			AccessMode: "standard",
			State:      "finished",
		})
		if err != nil {
			t.Fatalf("CreateTurn: %v", err)
		}
		if startedAt != "" {
			tr.StartedAt = startedAt
			if err := h.srv.store.UpdateTurn(tr); err != nil {
				t.Fatalf("UpdateTurn: %v", err)
			}
		}
		return tr
	}
	mustMsg := func(turnID, role, text string) storepkg.Message {
		m, err := h.srv.store.CreateMessage(storepkg.Message{
			ThreadID: tid,
			TurnID:   turnID,
			Role:     role,
			Text:     text,
		})
		if err != nil {
			t.Fatalf("CreateMessage: %v", err)
		}
		return m
	}

	past := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339Nano)

	// 1. Operator direct talk turn.
	opSes := mustSession()
	opTurn := mustTurn(opSes.ID, past)
	opUser := mustMsg(opTurn.ID, "user", "Hey Chuck, status?")
	opAsst := mustMsg(opTurn.ID, "assistant", "All green!")

	// 2. Custom-prompt tomte_run turn (identified via tomte.run_started event) + operator steer.
	runSes := mustSession()
	runTurn := mustTurn(runSes.ID, past)
	h.srv.event("tomte.run_started", eventRefs{threadID: tid, sessionID: runSes.ID}, map[string]any{"tomte_id": tomteID})
	runUser := mustMsg(runTurn.ID, "user", "Check nightly backups")
	steerUser := mustMsg(runTurn.ID, "user", "Also check disk space please")
	runAsst := mustMsg(runTurn.ID, "assistant", "Backups and disk look healthy.")

	// 3. PR monitor wake turn.
	wakeSes := mustSession()
	wakeTurn := mustTurn(wakeSes.ID, past)
	wakeUser := mustMsg(wakeTurn.ID, "user", "[PR Monitor Wake] Pull request #42 updated")

	// 4. Loop run window turn.
	loopStart := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339Nano)
	loopEnd := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339Nano)
	if _, err := h.srv.store.CreateLoopRun(storepkg.LoopRun{
		ID:            "loop_test_origin",
		ThreadID:      tid,
		Kind:          "verify-until-green",
		Status:        "succeeded",
		MaxIterations: 3,
		CreatedAt:     loopStart,
		StartedAt:     &loopStart,
		FinishedAt:    &loopEnd,
	}); err != nil {
		t.Fatalf("CreateLoopRun: %v", err)
	}
	loopSes := mustSession()
	loopTurn := mustTurn(loopSes.ID, "")
	loopUser := mustMsg(loopTurn.ID, "user", "Run verify iteration 1")

	mv := h.srv.messagesView(th)
	msgOrigin := map[string]string{}
	for _, m := range mv.Messages {
		msgOrigin[m.ID] = m.Origin
	}
	turnOrigin := map[string]string{}
	for _, tr := range mv.Turns {
		turnOrigin[tr.ID] = tr.Origin
	}

	wantMsgs := map[string]string{
		opUser.ID:    messageOriginOperator,
		opAsst.ID:    messageOriginOperator,
		runUser.ID:   messageOriginRound,
		steerUser.ID: messageOriginOperator,
		runAsst.ID:   messageOriginOperator,
		wakeUser.ID:  messageOriginPRWake,
		loopUser.ID:  messageOriginLoop,
	}
	for id, want := range wantMsgs {
		if msgOrigin[id] != want {
			t.Errorf("message %s origin = %q, want %q", id, msgOrigin[id], want)
		}
	}
	wantTurns := map[string]string{
		opTurn.ID:   messageOriginOperator,
		runTurn.ID:  messageOriginRound,
		wakeTurn.ID: messageOriginPRWake,
		loopTurn.ID: messageOriginLoop,
	}
	for id, want := range wantTurns {
		if turnOrigin[id] != want {
			t.Errorf("turn %s origin = %q, want %q", id, turnOrigin[id], want)
		}
	}

	// Verify tomteJournal carries matching origins on turn entries.
	tomteRec, ok := h.srv.store.GetTomte(tomteID)
	if !ok {
		t.Fatalf("tomte %s missing", tomteID)
	}
	journal := h.srv.tomteJournal(tomteRec, 50)
	journalOrigin := map[string]string{}
	for _, entry := range journal {
		if entry.Kind == "turn" {
			journalOrigin[entry.ID] = entry.Origin
		}
	}
	for id, want := range wantTurns {
		if journalOrigin[id] != want {
			t.Errorf("journal turn %s origin = %q, want %q", id, journalOrigin[id], want)
		}
	}
}
