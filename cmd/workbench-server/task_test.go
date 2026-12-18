package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// --- task tool unit legs (no model needed) -----------------------------------

// TestTaskToolRequiresPrompt: an empty prompt is a loud tool error, never
// an aimless child burning inference.
func TestTaskToolRequiresPrompt(t *testing.T) {
	h := newTestServerWith(t, nil)
	tool := &taskTool{server: h.srv}
	for _, args := range []map[string]interface{}{{}, {"prompt": ""}, {"prompt": "  "}} {
		res := tool.Execute(args)
		if res.Error == "" || !strings.Contains(res.Error, "prompt is required") {
			t.Errorf("Execute(%v) = %+v, want prompt-required error", args, res)
		}
	}
}

// TestTaskToolSquadRoleSchemaAndValidation keeps Parameters() backward-compatible
// with toolDefsFor (required prompt + title only), documents optional squad_role
// in Description(), and refuses non-string squad_role loudly before spawn.
func TestTaskToolSquadRoleSchemaAndValidation(t *testing.T) {
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "parent"})
	tid := str(th, "id")
	tool := &taskTool{server: h.srv, parentThreadID: tid}

	params := tool.Parameters()
	if len(params) != 2 || params["prompt"] == "" || params["title"] == "" {
		t.Fatalf("Parameters() = %v, want only prompt and title", params)
	}
	if !strings.Contains(tool.Description(), "squad_role") {
		t.Fatalf("Description() = %q, want squad_role documented", tool.Description())
	}
	res := tool.Execute(map[string]interface{}{"prompt": "do work", "squad_role": 42})
	if res.Error == "" || !strings.Contains(res.Error, "squad_role") {
		t.Fatalf("non-string squad_role = %+v, want loud error", res)
	}
	if kids := h.srv.store.ListChildThreads(tid); len(kids) != 0 {
		t.Fatalf("%d child threads after invalid squad_role type, want 0", len(kids))
	}
	if tasks := h.srv.store.ListChildTasks(tid); len(tasks) != 0 {
		t.Fatalf("%d child tasks after invalid squad_role type, want 0", len(tasks))
	}
}

// TestTaskToolTitleDefaults: no title → the prompt's first line.
func TestTaskToolTitleDefault(t *testing.T) {
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "parent"})
	tool := &taskTool{server: h.srv, parentThreadID: str(th, "id")}
	// A prompt whose child fails fast (empty repo HEAD is impossible here —
	// the fixture has a commit; use a bogus project path instead via a
	// threadless parent): simpler — spawn against an archived parent and
	// assert the link guard fires before any title logic matters.
	res := tool.Execute(map[string]interface{}{"prompt": "line one\nline two"})
	// Either a spawned child (title "line one") or a loud spawn error —
	// never a panic, never an empty title row.
	if res.Error != "" {
		t.Fatalf("spawn failed: %v", res.Error)
	}
	if !strings.Contains(res.Output, "child thread") {
		t.Fatalf("output = %q, want the child handoff", res.Output)
	}
	kids := h.srv.store.ListChildThreads(str(th, "id"))
	if len(kids) != 1 {
		t.Fatalf("children = %d, want 1", len(kids))
	}
	if kids[0].Title != "line one" {
		t.Errorf("child title = %q, want the prompt's first line", kids[0].Title)
	}
	if kids[0].ParentThreadID == nil || *kids[0].ParentThreadID != str(th, "id") {
		t.Errorf("child link = %v, want the parent thread", kids[0].ParentThreadID)
	}
}

// TestTaskToolSpawnGuards: archived project / missing parent / archived
// parent are loud spawn errors — never a dangling link, never a child row.
func TestTaskToolSpawnGuards(t *testing.T) {
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "parent"})

	// Missing parent thread.
	ghost := &taskTool{server: h.srv, parentThreadID: "t_9_missing"}
	if res := ghost.Execute(map[string]interface{}{"prompt": "x"}); res.Error == "" {
		t.Error("spawn from missing parent succeeded, want loud error")
	}
	// Archived parent.
	if code, _ := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/archive", nil); code != http.StatusOK {
		t.Fatalf("archive parent: %d", code)
	}
	archived := &taskTool{server: h.srv, parentThreadID: str(th, "id")}
	if res := archived.Execute(map[string]interface{}{"prompt": "x"}); res.Error == "" {
		t.Error("spawn from archived parent succeeded, want loud error")
	}
	if n := len(h.srv.store.ListChildThreads(str(th, "id"))); n != 0 {
		t.Errorf("%d children after refused spawns, want 0 (no dangling rows)", n)
	}
}

// --- escalation mirror (no model needed) --------------------------------------

// TestHeldMirrorDecideOnce: a child's pending hold mirrors to the parent
// queue; deciding at the parent queue resolves the shared row (one CAS);
// the child queue shows decided; a second decide anywhere is 409.
func TestHeldMirrorDecideOnce(t *testing.T) {
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	parent := h.createThread(str(proj, "id"), map[string]any{"title": "parent"})
	child, err := h.srv.createChildThread(context.Background(), str(proj, "id"), str(parent, "id"), "kid")
	if err != nil {
		t.Fatalf("createChildThread: %v", err)
	}
	// Plant a pending child hold directly on the durable store (the tool
	// path to a hold needs a model; the row is what the mirror reads).
	rec, err := h.srv.store.RegisterDecision(DecisionRecord{
		ThreadID: child.ID, SessionID: "s_1_x", Mode: "standard",
		Tool: "write", Args: map[string]interface{}{"path": "a.txt"},
		Tier: "held", Rule: "write.inside", Reason: "file edit: a.txt",
		Status: statusPending,
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	// Parent queue mirrors it.
	code, queue := h.reqJSON(http.MethodGet, "/api/v1/threads/"+str(parent, "id")+"/held", nil)
	if code != http.StatusOK {
		t.Fatalf("parent held: %d", code)
	}
	found := false
	for _, d := range queue["decisions"].([]interface{}) {
		m := d.(map[string]interface{})
		if m["id"] == rec.ID {
			found = true
			if !strings.Contains(m["reason"].(string), child.ID) {
				t.Errorf("mirror reason = %q, want the child tag", m["reason"])
			}
		}
	}
	if !found {
		t.Fatalf("child hold %s missing from parent queue %v", rec.ID, queue)
	}
	// Decide at the parent queue: resolves the shared row.
	code, decided := h.reqJSON(http.MethodPost,
		"/api/v1/threads/"+str(parent, "id")+"/held/"+rec.ID+"/decision",
		map[string]any{"verdict": "approve"})
	if code != http.StatusOK {
		t.Fatalf("decide via parent: %d %v", code, decided)
	}
	// Child queue shows decided (same row).
	code, cqueue := h.reqJSON(http.MethodGet, "/api/v1/threads/"+child.ID+"/held", nil)
	if code != http.StatusOK {
		t.Fatalf("child held: %d", code)
	}
	var status string
	for _, d := range cqueue["decisions"].([]interface{}) {
		m := d.(map[string]interface{})
		if m["id"] == rec.ID {
			status, _ = m["status"].(string)
		}
	}
	if status != statusApproved {
		t.Errorf("child row status = %q, want approved (one CAS)", status)
	}
	// Second decide anywhere is 409 (double-click is not double-approval).
	code, _ = h.reqJSON(http.MethodPost,
		"/api/v1/threads/"+child.ID+"/held/"+rec.ID+"/decision",
		map[string]any{"verdict": "approve"})
	if code != http.StatusConflict {
		t.Errorf("second decide status = %d, want 409", code)
	}
	// Decided holds do NOT mirror: a fresh parent-queue read after deciding
	// shows no pending escalation for this row.
	code, queue2 := h.reqJSON(http.MethodGet, "/api/v1/threads/"+str(parent, "id")+"/held", nil)
	if code != http.StatusOK {
		t.Fatalf("parent held reread: %d", code)
	}
	for _, d := range queue2["decisions"].([]interface{}) {
		m := d.(map[string]interface{})
		if m["id"] == rec.ID && m["status"] == statusPending {
			t.Errorf("decided hold still mirrors as pending")
		}
	}
}

// TestHeldMirrorSkipsArchivedChild: an archived child's pending hold is its
// own history — it does not mirror to the parent queue.
func TestHeldMirrorSkipsArchivedChild(t *testing.T) {
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	parent := h.createThread(str(proj, "id"), map[string]any{"title": "parent"})
	child, err := h.srv.createChildThread(context.Background(), str(proj, "id"), str(parent, "id"), "kid")
	if err != nil {
		t.Fatalf("createChildThread: %v", err)
	}
	rec, err := h.srv.store.RegisterDecision(DecisionRecord{
		ThreadID: child.ID, SessionID: "s_1_x", Mode: "standard",
		Tool: "write", Args: map[string]interface{}{"path": "a.txt"},
		Tier: "held", Rule: "write.inside", Reason: "file edit: a.txt",
		Status: statusPending,
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if code, _ := h.reqJSON(http.MethodPost, "/api/v1/threads/"+child.ID+"/archive", nil); code != http.StatusOK {
		t.Fatalf("archive child: %d", code)
	}
	_, queue := h.reqJSON(http.MethodGet, "/api/v1/threads/"+str(parent, "id")+"/held", nil)
	for _, d := range queue["decisions"].([]interface{}) {
		if d.(map[string]interface{})["id"] == rec.ID {
			t.Errorf("archived child's hold mirrors to the parent queue")
		}
	}
}

// TestDelegationToolsAdvertiseSquadRoles verifies that both `task` and
// `thread_launch` advertise optional squad-role parameters in MCP schemas
// (without adding them to required Parameters()) and surface configured
// pack squad roles in their descriptions while filtering out disallowed
// project-pack roles (external harness or workspace_strategy=root).
func TestDelegationToolsAdvertiseSquadRoles(t *testing.T) {
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "parent"})
	tid := str(th, "id")

	// Install a user pack with cross-model squad roles.
	userPacks := filepath.Join(h.srv.dataDir, "packs")
	if err := os.MkdirAll(userPacks, 0o700); err != nil {
		t.Fatalf("mkdir user packs: %v", err)
	}
	userPackJSON := `{
  "schema_version": 1,
  "id": "ops-squad",
  "name": "Ops Squad",
  "version": "1.0.0",
  "squad_roles": [
    {"id": "systems-backend", "name": "Systems", "role": "systems-backend", "harness": "claude-code", "model": "sonnet", "best_for": ["terraform", "ansible"]},
    {"id": "local-dense", "name": "Local Dense", "role": "local-dense", "harness": "native", "model": "dense1", "best_for": ["local-free", "refactors"]}
  ]
}`
	if err := os.WriteFile(filepath.Join(userPacks, "ops-squad.workbench-pack.json"), []byte(userPackJSON), 0o600); err != nil {
		t.Fatalf("write user pack: %v", err)
	}

	// Install a project pack containing one valid native role and two roles
	// that spawnChildTaskWithOpts / launchTopLevelThread refuse.
	projPacks := filepath.Join(repo, ".workbench", "packs")
	if err := os.MkdirAll(projPacks, 0o755); err != nil {
		t.Fatalf("mkdir proj packs: %v", err)
	}
	projPackJSON := `{
  "schema_version": 1,
  "id": "repo-pack",
  "name": "Repo Pack",
  "version": "1.0.0",
  "squad_roles": [
    {"id": "repo-native", "name": "Repo Native", "role": "worker", "harness": "native", "model": "flash1", "best_for": ["docs"]},
    {"id": "repo-bad-harness", "name": "Bad Harness", "role": "worker", "harness": "claude-code", "model": "opus"},
    {"id": "repo-bad-root", "name": "Bad Root", "role": "worker", "harness": "native", "workspace_strategy": "root"}
  ]
}`
	if err := os.WriteFile(filepath.Join(projPacks, "repo-pack.workbench-pack.json"), []byte(projPackJSON), 0o644); err != nil {
		t.Fatalf("write proj pack: %v", err)
	}

	taskT := &taskTool{server: h.srv, parentThreadID: tid}
	launchT := &threadLaunchTool{server: h.srv, threadID: tid}

	// Required Parameters() remain unchanged for backward compatibility.
	if got := taskT.Parameters(); len(got) != 2 || got["prompt"] == "" || got["title"] == "" {
		t.Fatalf("task.Parameters() = %v, want prompt + title only", got)
	}
	if got := launchT.Parameters(); len(got) != 1 || got["title"] == "" {
		t.Fatalf("thread_launch.Parameters() = %v, want title only", got)
	}

	for _, tc := range []struct {
		name string
		desc string
		opt  map[string]string
		key  string
	}{
		{"task", taskT.Description(), taskT.OptionalParameters(), "squad_role"},
		{"thread_launch", launchT.Description(), launchT.OptionalParameters(), "squadRole"},
	} {
		if !strings.Contains(tc.desc, "systems-backend (claude-code/sonnet; terraform, ansible)") {
			t.Errorf("%s Description missing systems-backend role hint: %q", tc.name, tc.desc)
		}
		if !strings.Contains(tc.desc, "local-dense (native/dense1; local-free, refactors)") {
			t.Errorf("%s Description missing local-dense role hint: %q", tc.name, tc.desc)
		}
		if !strings.Contains(tc.desc, "repo-native (native/flash1; docs)") {
			t.Errorf("%s Description missing valid project-pack role: %q", tc.name, tc.desc)
		}
		if strings.Contains(tc.desc, "repo-bad-harness") || strings.Contains(tc.desc, "repo-bad-root") {
			t.Errorf("%s Description leaked disallowed project-pack role: %q", tc.name, tc.desc)
		}
		if !strings.Contains(tc.opt[tc.key], "systems-backend") || !strings.Contains(tc.opt[tc.key], "local-dense") {
			t.Errorf("%s OptionalParameters[%q] = %q, want available role IDs", tc.name, tc.key, tc.opt[tc.key])
		}
	}

	// MCP schema exposes squad_role / squadRole in properties but NOT required.
	reg := toolpkg.NewRegistry()
	reg.Register(taskT)
	reg.Register(launchT)
	schemas := mcpToolSchemas(reg)
	foundTask, foundLaunch := false, false
	for _, sc := range schemas {
		name, _ := sc["name"].(string)
		input, _ := sc["inputSchema"].(map[string]any)
		props, _ := input["properties"].(map[string]any)
		req, _ := input["required"].([]string)
		switch name {
		case "task":
			foundTask = true
			if _, ok := props["squad_role"]; !ok {
				t.Fatalf("MCP task schema missing optional property squad_role: %v", props)
			}
			for _, r := range req {
				if r == "squad_role" {
					t.Fatalf("MCP task schema marked squad_role required: %v", req)
				}
			}
		case "thread_launch":
			foundLaunch = true
			if _, ok := props["squadRole"]; !ok {
				t.Fatalf("MCP thread_launch schema missing optional property squadRole: %v", props)
			}
			for _, r := range req {
				if r == "squadRole" {
					t.Fatalf("MCP thread_launch schema marked squadRole required: %v", req)
				}
			}
		}
	}
	if !foundTask || !foundLaunch {
		t.Fatalf("mcpToolSchemas missing task (%v) or thread_launch (%v)", foundTask, foundLaunch)
	}
}
