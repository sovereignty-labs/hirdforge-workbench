package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

func newNamedCommittedRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "init")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# "+name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "README.md")
	gitRun(t, dir, "commit", "-m", "initial commit")
	return dir
}

func TestLinkedCompanionReposLifecycleAndOrphans(t *testing.T) {
	h := newTestServerWith(t, nil)
	obaRepo := newNamedCommittedRepo(t, "oba")
	deployRepo := newNamedCommittedRepo(t, "infra-deploy")

	oba := h.openProject(obaRepo, nil)
	deploy := h.openProject(deployRepo, nil)
	obaID := str(oba, "id")
	deployID := str(deploy, "id")

	// Self-link refused (400).
	code, _ := h.reqJSON(http.MethodPost, "/api/v1/projects/"+obaID+"/companions", map[string]any{
		"companion_project_id": obaID,
		"access":               "rw",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("self-link status = %d, want 400", code)
	}

	// Link infra-deploy -> oba (rw).
	code, linked := h.reqJSON(http.MethodPost, "/api/v1/projects/"+obaID+"/companions", map[string]any{
		"companion_project_id": deployID,
		"access":               "rw",
	})
	if code != http.StatusOK {
		t.Fatalf("link companion status = %d, body = %v", code, linked)
	}
	if str(linked, "name") != "infra-deploy" || str(linked, "access") != "rw" {
		t.Fatalf("linked companion = %v", linked)
	}

	// GET /api/v1/projects/{id} surfaces linked companions.
	code, gotProj := h.reqJSON(http.MethodGet, "/api/v1/projects/"+obaID, nil)
	if code != http.StatusOK {
		t.Fatalf("get project status = %d", code)
	}
	comps, _ := gotProj["companions"].([]any)
	if len(comps) != 1 {
		t.Fatalf("project companions = %v, want 1", gotProj["companions"])
	}

	// Create two threads in oba -> each gets its own isolated infra-deploy companion worktree!
	th1 := h.createThread(obaID, map[string]any{"title": "add sso 1"})
	th2 := h.createThread(obaID, map[string]any{"title": "add sso 2"})
	th1ID := str(th1, "id")
	th2ID := str(th2, "id")

	c1List, _ := th1["companions"].([]any)
	c2List, _ := th2["companions"].([]any)
	if len(c1List) != 1 || len(c2List) != 1 {
		t.Fatalf("thread companions = (%v, %v), want 1 each", c1List, c2List)
	}
	c1 := c1List[0].(map[string]any)
	c2 := c2List[0].(map[string]any)
	wt1 := str(c1, "worktree_path")
	wt2 := str(c2, "worktree_path")
	if wt1 == "" || wt2 == "" || wt1 == wt2 {
		t.Fatalf("expected distinct companion worktrees, got wt1=%q wt2=%q", wt1, wt2)
	}
	if _, err := os.Stat(wt1); err != nil {
		t.Fatalf("companion worktree 1 missing on disk: %v", err)
	}
	if _, err := os.Stat(wt2); err != nil {
		t.Fatalf("companion worktree 2 missing on disk: %v", err)
	}
	// Linked worktree has .git as a file (Landlock invariant).
	if st, err := os.Lstat(filepath.Join(wt1, ".git")); err != nil || st.IsDir() {
		t.Fatalf("companion worktree .git must be a file, stat=%v err=%v", st, err)
	}

	// Orphan scanner must NOT flag live companion worktrees.
	h.srv.orphans = nil
	h.srv.scanOrphans()
	if len(h.srv.orphans) != 0 {
		t.Fatalf("live companion worktrees flagged as orphans: %+v", h.srv.orphans)
	}

	// Native tools with ExtraRoots can read/write/edit inside wt1 and reject escapes.
	rwTool := toolpkg.NewWriteTool(str(th1, "worktree_path"))
	rwTool.ExtraRoots = []string{wt1}
	targetFile := filepath.Join(wt1, "values-prod.yaml")
	if res := rwTool.Execute(map[string]any{"path": targetFile, "content": "sso:\n  enabled: true\n"}); res.Error != "" {
		t.Fatalf("WriteTool into companion worktree failed: %s", res.Error)
	}
	readTool := toolpkg.NewReadTool(str(th1, "worktree_path"))
	readTool.ExtraRoots = []string{wt1}
	if res := readTool.Execute(map[string]any{"path": targetFile}); res.Error != "" || !strings.Contains(res.Output, "enabled: true") {
		t.Fatalf("ReadTool from companion worktree = %+v", res)
	}
	if res := readTool.Execute(map[string]any{"path": filepath.Join(wt2, "README.md")}); res.Error == "" {
		t.Fatalf("ReadTool unexpectedly allowed reading sibling thread companion worktree")
	}

	// Deleting thread 1 cleans up its companion worktree while leaving thread 2 untouched.
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/threads/"+th1ID, nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete thread 1 status = %d", code)
	}
	if _, err := os.Stat(wt1); !os.IsNotExist(err) {
		t.Fatalf("expected companion worktree 1 removed after thread delete, err=%v", err)
	}
	if _, err := os.Stat(wt2); err != nil {
		t.Fatalf("companion worktree 2 should remain intact: %v", err)
	}

	// Detach companion from thread 2 directly.
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/threads/"+th2ID+"/companions/"+deployID, nil)
	if code != http.StatusNoContent {
		t.Fatalf("detach thread companion status = %d", code)
	}
	if _, err := os.Stat(wt2); !os.IsNotExist(err) {
		t.Fatalf("expected companion worktree 2 removed after detach, err=%v", err)
	}

	// Unlink companion from project.
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/projects/"+obaID+"/companions/"+deployID, nil)
	if code != http.StatusNoContent {
		t.Fatalf("unlink project companion status = %d", code)
	}
}

func TestCompanionPolicyAndTools(t *testing.T) {
	ws := "/data/worktrees/p_oba/t_1"
	rwComp := harness.CompanionRoot{
		ProjectID:  "p_deploy",
		Name:       "infra-deploy",
		Path:       "/data/worktrees/p_deploy/t_1",
		Branch:     "wb/p_deploy/t_1",
		BaseBranch: "main",
		Writable:   true,
	}
	roComp := harness.CompanionRoot{
		ProjectID:  "p_docs",
		Name:       "docs",
		Path:       "/data/worktrees/p_docs/t_1",
		Branch:     "wb/p_docs/t_1",
		BaseBranch: "main",
		Writable:   false,
	}
	comps := []harness.CompanionRoot{rwComp, roComp}

	// Reads allowed in both rw and ro companions.
	for _, p := range []string{
		filepath.Join(rwComp.Path, "oba/values-prod.yaml"),
		filepath.Join(roComp.Path, "README.md"),
	} {
		tier, _, reason := classifyWithContext(modeStandard, "read", map[string]any{"path": p}, ws, "", comps)
		if tier != tierFree {
			t.Fatalf("read %s = (%s, %s), want free", p, tier, reason)
		}
	}

	// Secret fragments inside companion still denied.
	if tier, _, _ := classifyWithContext(modeStandard, "read", map[string]any{"path": filepath.Join(rwComp.Path, "credentials.json")}, ws, "", comps); tier != tierDenied {
		t.Fatalf("expected credentials.json inside companion to be denied, got %s", tier)
	}

	// Write/edit in rw companion: held in standard, free in unmanaged.
	rwFile := filepath.Join(rwComp.Path, "oba/values-prod.yaml")
	if tier, _, _ := classifyWithContext(modeStandard, "write", map[string]any{"path": rwFile}, ws, "", comps); tier != tierHeld {
		t.Fatalf("standard write in rw companion = %s, want held", tier)
	}
	if tier, _, _ := classifyWithContext(modeUnmanaged, "write", map[string]any{"path": rwFile}, ws, "", comps); tier != tierFree {
		t.Fatalf("unmanaged write in rw companion = %s, want free", tier)
	}

	// Write/edit in ro companion: denied even in unmanaged!
	roFile := filepath.Join(roComp.Path, "README.md")
	if tier, _, reason := classifyWithContext(modeUnmanaged, "edit", map[string]any{"path": roFile}, ws, "", comps); tier != tierDenied || !strings.Contains(reason, "read-only") {
		t.Fatalf("edit in ro companion = (%s, %q), want denied read-only", tier, reason)
	}

	// project_list and project_read are tierFree in every mode.
	for _, toolName := range []string{projectListToolName, projectReadToolName} {
		if tier, _, _ := classifyWithContext(modeManaged, toolName, nil, ws, "", nil); tier != tierFree {
			t.Fatalf("%s in managed = %s, want free", toolName, tier)
		}
	}

	// Test project_list, project_read, and resolvePushTarget against a live test server.
	h := newTestServerWith(t, nil)
	oba := h.openProject(newNamedCommittedRepo(t, "oba"), nil)
	deploy := h.openProject(newNamedCommittedRepo(t, "infra-deploy"), nil)
	obaID := str(oba, "id")
	deployID := str(deploy, "id")

	if _, err := h.srv.linkProjectCompanion(obaID, deployID, storepkg.CompanionAccessRO); err != nil {
		t.Fatalf("linkProjectCompanion: %v", err)
	}
	thMap := h.createThread(obaID, map[string]any{"title": "test companions"})
	th, _ := h.srv.store.GetThread(str(thMap, "id"))

	// project_list returns both projects.
	listTool := &projectListTool{server: h.srv}
	res := listTool.Execute(nil)
	if res.Error != "" {
		t.Fatalf("project_list error: %s", res.Error)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(res.Output), &parsed); err != nil {
		t.Fatalf("unmarshal project_list: %v", err)
	}
	projs, _ := parsed["projects"].([]any)
	if len(projs) != 2 {
		t.Fatalf("project_list len = %d, want 2", len(projs))
	}

	// project_read looks up by name.
	readProjTool := &projectReadTool{server: h.srv}
	res = readProjTool.Execute(map[string]any{"project": "infra-deploy"})
	if res.Error != "" || !strings.Contains(res.Output, deployID) {
		t.Fatalf("project_read = %+v", res)
	}

	// resolvePushTarget refuses read-only companion, succeeds after upgrading to rw.
	if _, err := h.srv.resolvePushTarget(th, "infra-deploy"); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected read-only push refusal, got %v", err)
	}
	if _, err := h.srv.linkProjectCompanion(obaID, deployID, storepkg.CompanionAccessRW); err != nil {
		t.Fatalf("upgrade to rw: %v", err)
	}
	_ = h.srv.syncThreadCompanions(context.Background(), th)
	target, err := h.srv.resolvePushTarget(th, "infra-deploy")
	if err != nil {
		t.Fatalf("resolvePushTarget rw: %v", err)
	}
	if target.ProjectID != deployID || !strings.HasPrefix(target.Branch, "wb/"+deployID+"/") {
		t.Fatalf("unexpected push target: %+v", target)
	}
}
