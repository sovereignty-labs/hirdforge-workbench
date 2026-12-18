package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

func TestWorkspaceStrategyWorktreeCustomBaseAndBranch(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)

	// Create a stacked base branch with a distinct commit.
	gitRun(t, repo, "checkout", "-b", "feat/base-pr")
	if err := os.WriteFile(filepath.Join(repo, "base_pr.txt"), []byte("from base pr\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "base_pr.txt")
	gitRun(t, repo, "commit", "-m", "base pr commit")
	basePRSHA := strings.TrimSpace(gitOut(t, repo, "rev-parse", "HEAD"))
	gitRun(t, repo, "checkout", "-") // return to default branch

	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")

	// 1. Default omitted strategy -> isolated owned worktree off HEAD.
	defTh := ts.createThread(projID, map[string]any{"title": "Default Isolated"})
	if str(defTh, "workspace_strategy") != storepkg.WorkspaceStrategyWorktree {
		t.Fatalf("default workspace_strategy = %q, want worktree", str(defTh, "workspace_strategy"))
	}
	if str(defTh, "workspace_ownership") != storepkg.WorkspaceOwnershipOwned {
		t.Fatalf("default workspace_ownership = %q, want owned", str(defTh, "workspace_ownership"))
	}

	// 2. Stacked PR strategy: custom base_ref + custom branch.
	code, stacked := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title": "Stacked PR",
		"workspace_strategy": map[string]any{
			"type":     "worktree",
			"base_ref": "feat/base-pr",
			"branch":   "feat/stacked-pr",
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("stacked create status = %d, body = %+v", code, stacked)
	}
	if str(stacked, "branch") != "feat/stacked-pr" || str(stacked, "base_branch") != "feat/base-pr" {
		t.Fatalf("branch/base = (%q, %q), want (feat/stacked-pr, feat/base-pr)", str(stacked, "branch"), str(stacked, "base_branch"))
	}
	if str(stacked, "workspace_ownership") != storepkg.WorkspaceOwnershipOwned {
		t.Fatalf("ownership = %q, want owned", str(stacked, "workspace_ownership"))
	}
	wtPath := str(stacked, "worktree_path")
	wtHead := strings.TrimSpace(gitOut(t, wtPath, "rev-parse", "HEAD"))
	if wtHead != basePRSHA {
		t.Fatalf("stacked worktree HEAD = %s, want base PR SHA %s", wtHead, basePRSHA)
	}
	if _, err := os.Stat(filepath.Join(wtPath, "base_pr.txt")); err != nil {
		t.Fatalf("expected base_pr.txt in stacked worktree: %v", err)
	}

	// 3. Invalid branch name -> 400 and no dangling thread record.
	beforeCount := len(ts.srv.store.ListThreads(projID))
	code, errResp := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title": "Bad Branch",
		"workspace_strategy": map[string]any{
			"type":   "worktree",
			"branch": "bad..branch",
		},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid branch status = %d, want 400 (body=%+v)", code, errResp)
	}
	if afterCount := len(ts.srv.store.ListThreads(projID)); afterCount != beforeCount {
		t.Fatalf("thread count after failed create = %d, want %d (rollback failed)", afterCount, beforeCount)
	}
}

func TestWorkspaceStrategyStartFromOrigin(t *testing.T) {
	ts := newTestServerWith(t, nil)

	// Create a bare origin repo and clone a local working repo from it.
	bare := filepath.Join(t.TempDir(), "origin.git")
	gitRun(t, filepath.Dir(bare), "init", "--bare", bare)

	repo := newCommittedRepo(t)
	defaultBranch := strings.TrimSpace(gitOut(t, repo, "symbolic-ref", "--short", "HEAD"))
	gitRun(t, repo, "remote", "add", "origin", bare)
	gitRun(t, repo, "push", "-u", "origin", defaultBranch)

	// Push an extra commit to origin from a separate clone so local `repo` is behind origin.
	pusher := filepath.Join(t.TempDir(), "pusher")
	gitRun(t, filepath.Dir(pusher), "clone", bare, pusher)
	gitRun(t, pusher, "config", "user.email", "pusher@test.local")
	gitRun(t, pusher, "config", "user.name", "Pusher")
	if err := os.WriteFile(filepath.Join(pusher, "from_origin.txt"), []byte("remote ahead\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, pusher, "add", "from_origin.txt")
	gitRun(t, pusher, "commit", "-m", "remote commit")
	gitRun(t, pusher, "push", "origin", defaultBranch)
	remoteSHA := strings.TrimSpace(gitOut(t, pusher, "rev-parse", "HEAD"))

	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")

	code, th := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title": "From Origin",
		"workspace_strategy": map[string]any{
			"type":              "worktree",
			"base_ref":          defaultBranch,
			"branch":            "feat/from-origin",
			"start_from_origin": true,
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("start_from_origin create status = %d, body = %+v", code, th)
	}
	wtPath := str(th, "worktree_path")
	wtHead := strings.TrimSpace(gitOut(t, wtPath, "rev-parse", "HEAD"))
	if wtHead != remoteSHA {
		t.Fatalf("worktree HEAD = %s, want fetched origin SHA %s", wtHead, remoteSHA)
	}
	if _, err := os.Stat(filepath.Join(wtPath, "from_origin.txt")); err != nil {
		t.Fatalf("expected from_origin.txt from origin fetch: %v", err)
	}
}

func TestWorkspaceStrategyRootAndSafeDelete(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")

	code, r1 := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title":              "Root 1",
		"workspace_strategy": map[string]any{"type": "root"},
	})
	if code != http.StatusCreated {
		t.Fatalf("root 1 status = %d, body = %+v", code, r1)
	}
	if str(r1, "workspace_strategy") != storepkg.WorkspaceStrategyRoot || str(r1, "workspace_ownership") != storepkg.WorkspaceOwnershipRoot {
		t.Fatalf("r1 workspace = (%q, %q)", str(r1, "workspace_strategy"), str(r1, "workspace_ownership"))
	}
	if canonicalPath(str(r1, "worktree_path")) != canonicalPath(repo) {
		t.Fatalf("r1 worktree_path = %q, want %q", str(r1, "worktree_path"), repo)
	}

	code, r2 := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title":              "Root 2",
		"workspace_strategy": map[string]any{"type": "root"},
	})
	if code != http.StatusCreated {
		t.Fatalf("root 2 status = %d, body = %+v", code, r2)
	}
	if got, _ := r2["shared_workspace_threads"].(float64); int(got) != 2 {
		t.Fatalf("shared_workspace_threads = %v, want 2", r2["shared_workspace_threads"])
	}

	// Write an uncommitted file to repo root, then delete Root 2.
	sentinel := filepath.Join(repo, "uncommitted.txt")
	if err := os.WriteFile(sentinel, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _ = ts.reqJSON(http.MethodDelete, "/api/v1/threads/"+str(r2, "id"), nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete root thread status = %d, want 204", code)
	}
	data, err := os.ReadFile(sentinel)
	if err != nil || string(data) != "keep me\n" {
		t.Fatalf("root repo sentinel damaged after delete: err=%v data=%q", err, string(data))
	}

	// Remaining thread should no longer report shared_workspace_threads > 1.
	code, r1After := ts.reqJSON(http.MethodGet, "/api/v1/threads/"+str(r1, "id"), nil)
	if code != http.StatusOK {
		t.Fatalf("get r1 status = %d", code)
	}
	if _, hasShared := r1After["shared_workspace_threads"]; hasShared {
		t.Fatalf("expected shared_workspace_threads omitted when count==1, got %v", r1After["shared_workspace_threads"])
	}
}

func TestWorkspaceStrategyExistingWorktree(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")

	// Create an external worktree outside Workbench's dataDir.
	extWt := filepath.Join(t.TempDir(), "ext-wt")
	gitRun(t, repo, "worktree", "add", "-b", "ext/branch", extWt)
	extMarker := filepath.Join(extWt, "ext_file.txt")
	if err := os.WriteFile(extMarker, []byte("external\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Refuse arbitrary non-worktree directory with 400.
	nonWt := t.TempDir()
	code, badResp := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title": "Bad External",
		"workspace_strategy": map[string]any{
			"type":          "existing_worktree",
			"worktree_path": nonWt,
		},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("non-worktree path status = %d, want 400 (body=%+v)", code, badResp)
	}

	// Accept real registered worktree.
	code, th := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title": "Attached External",
		"workspace_strategy": map[string]any{
			"type":          "existing_worktree",
			"worktree_path": extWt,
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("existing_worktree create status = %d, body = %+v", code, th)
	}
	if str(th, "workspace_strategy") != storepkg.WorkspaceStrategyExistingWorktree ||
		str(th, "workspace_ownership") != storepkg.WorkspaceOwnershipExternal {
		t.Fatalf("workspace = (%q, %q)", str(th, "workspace_strategy"), str(th, "workspace_ownership"))
	}
	if str(th, "branch") != "ext/branch" {
		t.Fatalf("branch = %q, want ext/branch", str(th, "branch"))
	}

	// GET /api/v1/projects/{id}/worktrees lists both root and extWt with attached_thread_ids.
	code, wtResp := ts.reqJSON(http.MethodGet, "/api/v1/projects/"+projID+"/worktrees", nil)
	if code != http.StatusOK {
		t.Fatalf("list worktrees status = %d, body = %+v", code, wtResp)
	}
	wts, _ := wtResp["worktrees"].([]any)
	foundExt := false
	for _, item := range wts {
		m, _ := item.(map[string]any)
		if canonicalPath(str(m, "path")) == canonicalPath(extWt) {
			attached, _ := m["attached_thread_ids"].([]any)
			if len(attached) == 1 && attached[0] == str(th, "id") {
				foundExt = true
			}
		}
	}
	if !foundExt {
		t.Fatalf("ext worktree with attached thread not found in GET /worktrees: %+v", wtResp)
	}

	// Deleting the thread must NOT delete the external worktree!
	code, _ = ts.reqJSON(http.MethodDelete, "/api/v1/threads/"+str(th, "id"), nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete external thread status = %d, want 204", code)
	}
	if data, err := os.ReadFile(extMarker); err != nil || string(data) != "external\n" {
		t.Fatalf("external worktree damaged after thread delete: err=%v data=%q", err, string(data))
	}
}

func TestWorktreeHandoffRESTAndUncommittedRootIntact(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")

	code, rootTh := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title":              "Root To Handoff",
		"workspace_strategy": map[string]any{"type": "root"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create root thread status = %d", code)
	}
	tid := str(rootTh, "id")

	// Leave uncommitted work in root.
	dirtyRoot := filepath.Join(repo, "dirty.txt")
	if err := os.WriteFile(dirtyRoot, []byte("uncommitted root state\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Subscribe to thread WS to verify thread.workspace_changed frame.
	ws := ts.dialWS("/api/v1/threads/" + tid + "/events")
	defer ws.Close()

	code, handed := ts.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/worktree/handoff", map[string]any{
		"branch": "feat/isolated",
	})
	if code != http.StatusOK {
		t.Fatalf("handoff status = %d, body = %+v", code, handed)
	}
	if str(handed, "workspace_strategy") != storepkg.WorkspaceStrategyWorktree ||
		str(handed, "workspace_ownership") != storepkg.WorkspaceOwnershipOwned ||
		str(handed, "branch") != "feat/isolated" {
		t.Fatalf("post-handoff thread unexpected: %+v", handed)
	}
	newWT := str(handed, "worktree_path")
	if canonicalPath(newWT) == canonicalPath(repo) {
		t.Fatalf("worktree_path still equals repoRoot after handoff")
	}

	// Root dirty file untouched; NOT copied into isolated worktree.
	if data, err := os.ReadFile(dirtyRoot); err != nil || string(data) != "uncommitted root state\n" {
		t.Fatalf("root dirty file changed: err=%v data=%q", err, string(data))
	}
	if _, err := os.Stat(filepath.Join(newWT, "dirty.txt")); !os.IsNotExist(err) {
		t.Fatalf("dirty.txt should not exist in isolated worktree")
	}

	// Verify WS event emitted.
	frame := waitForWSFrame(t, ws, "thread.workspace_changed", 3*time.Second)
	if frame.Kind != "thread.workspace_changed" {
		t.Fatalf("expected thread.workspace_changed frame, got %+v", frame)
	}

	// Second handoff on already-owned worktree -> 409 Conflict.
	code, second := ts.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/worktree/handoff", map[string]any{
		"branch": "feat/second",
	})
	if code != http.StatusConflict {
		t.Fatalf("second handoff status = %d, want 409 (body=%+v)", code, second)
	}
}

func TestWorktreeHandoffToolWithContinuation(t *testing.T) {
	var mu sync.Mutex
	callNum := 0
	var observedWorktreeInTurn2 string

	llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)

		mu.Lock()
		callNum++
		n := callNum
		mu.Unlock()

		writeSSE := func(content string, tcID, tcName, tcArgs string) {
			w.Header().Set("Content-Type", "text/event-stream")
			if tcName != "" {
				b, _ := json.Marshal(map[string]any{
					"choices": []any{map[string]any{
						"delta": map[string]any{
							"tool_calls": []any{map[string]any{
								"index": 0, "id": tcID, "type": "function",
								"function": map[string]any{"name": tcName, "arguments": tcArgs},
							}},
						},
						"finish_reason": "tool_calls",
					}},
				})
				_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
			} else {
				b, _ := json.Marshal(map[string]any{
					"choices": []any{map[string]any{
						"delta":         map[string]any{"content": content},
						"finish_reason": "stop",
					}},
				})
				_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		}
		switch n {
		case 1:
			writeSSE("", "call_handoff", worktreeHandoffToolName, `{"branch":"feat/tool-handoff","continuationPrompt":"verify new isolated worktree"}`)
		case 2:
			writeSSE("Handoff scheduled, detaching.", "", "", "")
		case 3:
			writeSSE("", "call_status", worktreeStatusToolName, `{}`)
		default:
			if msgs, ok := req["messages"].([]any); ok {
				for _, m := range msgs {
					mm, _ := m.(map[string]any)
					if mm["role"] == "tool" {
						content, _ := mm["content"].(string)
						mu.Lock()
						observedWorktreeInTurn2 = content
						mu.Unlock()
					}
				}
			}
			writeSSE("Running inside isolated worktree.", "", "", "")
		}
	})

	ts := newInteropTestServer(t, llm)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")

	code, rootTh := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title":              "Root Agent Handoff",
		"workspace_strategy": map[string]any{"type": "root"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create root thread status = %d", code)
	}
	tid := str(rootTh, "id")

	// Set unmanaged so worktree_handoff runs without holding for operator approval.
	code, _ = ts.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": "unmanaged"})
	if code != http.StatusOK {
		t.Fatalf("patch access_mode status = %d", code)
	}

	code, _ = ts.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{
		"text": "hand off to a worktree",
	})
	if code != http.StatusAccepted {
		t.Fatalf("post message status = %d, want 202", code)
	}

	// Wait until both Turn 1 and auto-dispatched Turn 2 settle.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := callNum >= 4
		mu.Unlock()
		if done {
			waitThreadSettled(t, ts.srv, tid)
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	mu.Lock()
	gotCalls := callNum
	obs := observedWorktreeInTurn2
	mu.Unlock()
	if gotCalls < 4 {
		t.Fatalf("expected 4 LLM calls (handoff turn + auto continuation turn), got %d", gotCalls)
	}
	if !strings.Contains(obs, "feat/tool-handoff") || !strings.Contains(obs, `"workspaceOwnership": "owned"`) {
		t.Fatalf("turn 2 worktree_status did not observe handed-off owned worktree: %s", obs)
	}
}

func TestThreadLaunchToolNoEscalationAndStartMessage(t *testing.T) {
	llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestChatCompletion(w, "Launched thread greeting.")
	})
	ts := newInteropTestServer(t, llm)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")

	// Caller thread is in standard access mode.
	caller := ts.createThread(projID, map[string]any{"title": "Caller"})
	callerID := str(caller, "id")

	tool := &threadLaunchTool{server: ts.srv, threadID: callerID, ctx: context.Background()}

	// 1. No-escalation: standard caller cannot launch an unmanaged thread.
	escRes := tool.Execute(map[string]any{
		"title":      "Escalated",
		"accessMode": "unmanaged",
	})
	if escRes.Error == "" || !strings.Contains(escRes.Error, "privilege escalation") {
		t.Fatalf("expected access-mode escalation error, got: %+v", escRes)
	}

	// 2. Same or stricter accessMode succeeds with custom strategy + first message.
	okRes := tool.Execute(map[string]any{
		"title":      "Launched Managed",
		"accessMode": "managed",
		"workspaceStrategy": map[string]any{
			"type":   "worktree",
			"branch": "feat/launched",
		},
		"message": "hello from launch",
	})
	if okRes.Error != "" {
		t.Fatalf("thread_launch error: %s", okRes.Error)
	}
	var out launchThreadResult
	if err := json.Unmarshal([]byte(okRes.Output), &out); err != nil {
		t.Fatalf("unmarshal thread_launch output: %v (raw=%s)", err, okRes.Output)
	}
	if out.Thread.ParentThreadID != nil {
		t.Fatalf("launched thread must be top-level (ParentThreadID == nil), got %v", *out.Thread.ParentThreadID)
	}
	if out.Thread.LaunchedByThreadID == nil || *out.Thread.LaunchedByThreadID != callerID {
		t.Fatalf("launched thread LaunchedByThreadID = %v, want %s", out.Thread.LaunchedByThreadID, callerID)
	}
	if out.Thread.Branch != "feat/launched" || out.Thread.AccessMode != "managed" {
		t.Fatalf("launched thread = %+v", out.Thread)
	}
	if stored, ok := ts.srv.store.GetThread(out.Thread.ID); !ok || stored.LaunchedByThreadID == nil || *stored.LaunchedByThreadID != callerID {
		t.Fatalf("persisted launched thread LaunchedByThreadID = %v (ok=%v), want %s", stored.LaunchedByThreadID, ok, callerID)
	}
	if out.Session == nil {
		t.Fatalf("expected first message to start a session")
	}
	waitThreadSettled(t, ts.srv, out.Thread.ID)
}

func TestWorkspaceToolsStatusListAndPolicy(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")

	th := ts.createThread(projID, map[string]any{
		"title":              "Inspect Me",
		"workspace_strategy": map[string]any{"type": "root"},
	})
	tid := str(th, "id")

	// worktree_status
	stTool := &worktreeStatusTool{server: ts.srv, threadID: tid}
	stRes := stTool.Execute(nil)
	if stRes.Error != "" {
		t.Fatalf("worktree_status error: %s", stRes.Error)
	}
	if !strings.Contains(stRes.Output, `"workspaceOwnership": "root"`) {
		t.Fatalf("worktree_status output missing root ownership: %s", stRes.Output)
	}

	// worktree_list
	lsTool := &worktreeListTool{server: ts.srv, threadID: tid, ctx: context.Background()}
	lsRes := lsTool.Execute(nil)
	if lsRes.Error != "" {
		t.Fatalf("worktree_list error: %s", lsRes.Error)
	}
	if !strings.Contains(lsRes.Output, tid) {
		t.Fatalf("worktree_list output missing attached thread %s: %s", tid, lsRes.Output)
	}

	// Policy tiers (D47 §7.5)
	for _, mode := range []string{modeUnmanaged, modeStandard, modeManaged} {
		if tier, _, _ := classify(mode, worktreeStatusToolName, nil, repo); tier != tierFree {
			t.Fatalf("worktree_status in %s = %v, want tierFree", mode, tier)
		}
		if tier, _, _ := classify(mode, worktreeListToolName, nil, repo); tier != tierFree {
			t.Fatalf("worktree_list in %s = %v, want tierFree", mode, tier)
		}
	}
	for _, mutTool := range []string{threadLaunchToolName, worktreeHandoffToolName} {
		if tier, _, _ := classify(modeUnmanaged, mutTool, nil, repo); tier != tierFree {
			t.Fatalf("%s in unmanaged = %v, want tierFree", mutTool, tier)
		}
		for _, gatedMode := range []string{modeStandard, modeManaged} {
			if tier, _, _ := classify(gatedMode, mutTool, nil, repo); tier != tierHeld {
				t.Fatalf("%s in %s = %v, want tierHeld", mutTool, gatedMode, tier)
			}
		}
	}
}

func TestFetchOriginUsesForgeAuthHeaderAndScrubsSecret(t *testing.T) {
	const secret = "super-secret-fetch-token-98765"
	var (
		mu      sync.Mutex
		gotAuth string
	)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()
		// Echo the secret back in an error body to prove scrubSecret removes it.
		http.Error(w, "upstream failure leaking "+secret, http.StatusBadGateway)
	}))
	defer tlsSrv.Close()

	// Trust the httptest TLS CA via SSL_CERT_FILE so git connects cleanly
	// (also verifying gitFetchEnv forwards SSL_CERT_FILE).
	certFile := filepath.Join(t.TempDir(), "ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatalf("write ca cert: %v", err)
	}
	t.Setenv("SSL_CERT_FILE", certFile)
	t.Setenv("GIT_SSL_CAINFO", certFile)

	repo := newCommittedRepo(t)
	remoteURL := tlsSrv.URL + "/platform/infra.git"
	gitRun(t, repo, "remote", "add", "origin", remoteURL)

	ts := newTestServerWith(t, nil)
	ts.srv.forge = &fakeForge{cred: true, header: "Authorization: token " + secret}

	err := ts.srv.fetchOrigin(context.Background(), repo)
	if err == nil {
		t.Fatal("expected fetchOrigin to fail on 502 response")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("fetchOrigin error leaked forge token: %v", err)
	}
	mu.Lock()
	auth := gotAuth
	mu.Unlock()
	if auth != "token "+secret {
		t.Fatalf("git fetch sent Authorization=%q, want %q", auth, "token "+secret)
	}
}

func TestFetchOriginRefusesUnsafeRepoConfig(t *testing.T) {
	repo := newCommittedRepo(t)
	gitRun(t, repo, "remote", "add", "origin", "https://git.example.com/platform/infra.git")
	gitRun(t, repo, "config", "url.https://evil.example/.insteadOf", "https://git.example.com/")

	ts := newTestServerWith(t, nil)
	ts.srv.forge = &fakeForge{cred: true, header: "Authorization: token should-never-be-sent"}

	err := ts.srv.fetchOrigin(context.Background(), repo)
	if err == nil {
		t.Fatal("expected fetchOrigin to refuse url.*.insteadOf")
	}
	if !strings.Contains(err.Error(), "fetch origin refused") {
		t.Fatalf("err = %v, want fetch origin refused", err)
	}
}

func TestPolicyAllowsHarnessMCPSchemasAndUnmanagedPacksReadOnly(t *testing.T) {
	const (
		ws       = "/data/worktrees/p_7/t_26"
		art      = "/data/artifacts/t_26"
		schema   = "/data/harness-state/antigravity/.gemini/antigravity-cli/mcp/workbench/task.json"
		oauth    = "/data/harness-state/antigravity/.gemini/antigravity-cli/antigravity-oauth-token"
		packFile = "/data/packs/iac-squad.workbench-pack.json"
	)
	for _, mode := range []string{modeManaged, modeStandard, modeUnmanaged} {
		if tier, _, _ := classifyWithContext(mode, "read", map[string]any{"path": schema}, ws, art, nil); tier != tierFree {
			t.Fatalf("%s read(mcp schema) = %q, want tierFree", mode, tier)
		}
		if tier, _, _ := classifyWithContext(mode, "read", map[string]any{"path": oauth}, ws, art, nil); tier != tierDenied {
			t.Fatalf("%s read(oauth token) = %q, want tierDenied", mode, tier)
		}
		if tier, _, _ := classifyWithContext(mode, "write", map[string]any{"path": schema}, ws, art, nil); tier != tierDenied {
			t.Fatalf("%s write(mcp schema) = %q, want tierDenied", mode, tier)
		}
		if tier, _, _ := classifyWithContext(mode, "write", map[string]any{"path": packFile}, ws, art, nil); tier != tierDenied {
			t.Fatalf("%s write(pack) = %q, want tierDenied", mode, tier)
		}
	}
	if tier, _, _ := classifyWithContext(modeUnmanaged, "read", map[string]any{"path": packFile}, ws, art, nil); tier != tierFree {
		t.Fatalf("unmanaged read(pack) = %q, want tierFree", tier)
	}
	for _, mode := range []string{modeManaged, modeStandard} {
		if tier, _, _ := classifyWithContext(mode, "read", map[string]any{"path": packFile}, ws, art, nil); tier != tierDenied {
			t.Fatalf("%s read(pack) = %q, want tierDenied", mode, tier)
		}
	}
}

func TestThreadLaunchSupportsHarnessIDAndSquadRole(t *testing.T) {
	repo := newCommittedRepo(t)
	ts := newTestServerWith(t, nil)
	ts.srv.sandboxReady = true

	// Register a fake plugin harness alongside native so we can test cross-harness launch.
	ts.srv.harnesses["fake-claude"] = &reviewFake{id: "fake-claude", models: []string{"sonnet", "neon-caller"}}

	// Install a user pack with a squad role targeting fake-claude/sonnet.
	packsDir := ts.srv.userPacksDir()
	if err := os.MkdirAll(packsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	packJSON := `{
  "schema_version": 1,
  "id": "test-squad",
  "name": "Test Squad",
  "version": "1.0.0",
  "squad_roles": [
    {
      "id": "custom-backend",
      "name": "Backend Engineer",
      "role": "backend",
      "harness": "fake-claude",
      "model": "sonnet",
      "system_prompt": "Focus on Go backend tests."
    },
    {
      "id": "local-flash",
      "name": "Local Flash",
      "role": "worker",
      "harness": "native",
      "model": "flash1"
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(packsDir, "test-squad.workbench-pack.json"), []byte(packJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	code, pBody := ts.reqJSON(http.MethodPost, "/api/v1/projects", map[string]any{"name": "p", "path": repo})
	if code != http.StatusCreated {
		t.Fatalf("create project: %d %v", code, pBody)
	}
	projID := str(pBody, "id")

	// Caller thread is on fake-claude with modelOverride="neon-caller".
	code, tBody := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title":          "caller",
		"harness_id":     "fake-claude",
		"model_override": "neon-caller",
	})
	if code != http.StatusCreated {
		t.Fatalf("create caller thread: %d %v", code, tBody)
	}
	callerID := str(tBody, "id")
	callerTh, _ := ts.srv.store.GetThread(callerID)
	callerTh.AccessMode = modeUnmanaged
	if err := ts.srv.store.UpdateThread(callerTh); err != nil {
		t.Fatal(err)
	}

	tool := &threadLaunchTool{server: ts.srv, threadID: callerID, ctx: context.Background()}

	// 1. Explicit harnessId="native" must switch harness and NOT leak caller's "neon-caller" modelOverride.
	res1 := tool.Execute(map[string]any{
		"title":     "native-worker",
		"harnessId": "native",
	})
	if res1.Error != "" {
		t.Fatalf("thread_launch(harnessId=native) error: %s", res1.Error)
	}
	var out1 launchThreadResult
	if err := json.Unmarshal([]byte(res1.Output), &out1); err != nil {
		t.Fatal(err)
	}
	if out1.Thread.HarnessID != "native" {
		t.Fatalf("out1.HarnessID = %q, want native", out1.Thread.HarnessID)
	}
	if out1.Thread.ModelOverride != nil && *out1.Thread.ModelOverride != "" {
		t.Fatalf("out1.ModelOverride = %q, want empty (must not leak caller plugin model)", *out1.Thread.ModelOverride)
	}

	// 2. squadRole selects harness + model from user pack.
	res2 := tool.Execute(map[string]any{
		"title":     "role-worker",
		"squadRole": "custom-backend",
	})
	if res2.Error != "" {
		t.Fatalf("thread_launch(squadRole=systems-backend) error: %s", res2.Error)
	}
	var out2 launchThreadResult
	if err := json.Unmarshal([]byte(res2.Output), &out2); err != nil {
		t.Fatal(err)
	}
	if out2.Thread.HarnessID != "fake-claude" {
		t.Fatalf("out2.HarnessID = %q, want fake-claude", out2.Thread.HarnessID)
	}
	if out2.Thread.ModelOverride == nil || *out2.Thread.ModelOverride != "sonnet" {
		t.Fatalf("out2.ModelOverride = %v, want sonnet", out2.Thread.ModelOverride)
	}

	// 3. Unknown squadRole returns clear error listing available roles.
	res3 := tool.Execute(map[string]any{
		"title":     "bad-role",
		"squadRole": "nonexistent",
	})
	if !strings.Contains(res3.Error, "unknown squad_role") || !strings.Contains(res3.Error, "custom-backend") {
		t.Fatalf("unknown squadRole error = %q, want available roles listed", res3.Error)
	}
}

// A fetch the forge refuses must tell the operator the two things git does
// not: which credential Workbench sent, and that "not found" is what a forge
// says when that token cannot see the repository. And never the token.
func TestFetchOriginRefusalExplainsTheCredential(t *testing.T) {
	const secret = "limited-scope-token-13579"
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Repository not found", http.StatusNotFound)
	}))
	defer tlsSrv.Close()
	certFile := filepath.Join(t.TempDir(), "ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatalf("write ca cert: %v", err)
	}
	t.Setenv("SSL_CERT_FILE", certFile)
	t.Setenv("GIT_SSL_CAINFO", certFile)

	repo := newCommittedRepo(t)
	gitRun(t, repo, "remote", "add", "origin", tlsSrv.URL+"/platform/meta.git")

	ts := newTestServerWith(t, nil)
	ts.srv.forge = &fakeForge{cred: true, header: "Authorization: token " + secret}
	err := ts.srv.fetchOrigin(context.Background(), repo)
	if err == nil {
		t.Fatal("expected fetchOrigin to fail on a 404")
	}
	msg := err.Error()
	if strings.Contains(msg, secret) {
		t.Fatalf("the error leaked the token: %v", err)
	}
	for _, want := range []string{
		"Workbench sent the credential it holds for",
		"cannot see a private repository",
		"platform/meta",
		"Settings → Forge credentials",
		"start from origin",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error is missing %q:\n%s", want, msg)
		}
	}
	if !isConflict(err) {
		t.Errorf("error type = %T, want a conflict: the operator can fix a credential", err)
	}

	// No credential at all: the hint says that instead.
	ts.srv.forge = &fakeForge{cred: false}
	err = ts.srv.fetchOrigin(context.Background(), repo)
	if err == nil || !strings.Contains(err.Error(), "has no credential for") {
		t.Fatalf("no-credential error = %v, want it to say Workbench has no credential", err)
	}
}

func TestFetchFailureHintIgnoresNonCredentialFailures(t *testing.T) {
	ts := newTestServerWith(t, nil)
	for _, out := range []string{
		"fatal: unable to access 'https://git.example.com/a/b.git/': Could not resolve host: git.example.com",
		"error: RPC failed; HTTP 502 curl 22 The requested URL returned error: 502",
	} {
		if hint := ts.srv.fetchFailureHint(out, "git.example.com", "a/b", true); hint != "" {
			t.Errorf("a non-credential failure got a credential hint: %q -> %q", out, hint)
		}
	}
	if hint := ts.srv.fetchFailureHint("remote: Repository not found", "", "", true); hint != "" {
		t.Errorf("a non-forge origin got a hint: %q", hint)
	}
}

// TestReviewWorktreeNonPRFetchesOriginMain verifies the Wave A integrator
// fix: a non-PR (PRNumber == 0) review worktree refreshes origin's default
// branch and detaches onto FETCH_HEAD instead of the stale local main.
func TestReviewWorktreeNonPRFetchesOriginMain(t *testing.T) {
	// Local repo with an initial commit on the default branch.
	repo := newCommittedRepo(t)
	stale := strings.TrimSpace(mustGitOut(t, repo, "rev-parse", "HEAD"))

	// "Origin" with a newer commit; the local repo's main lags behind.
	origin := t.TempDir()
	gitRun(t, origin, "init", "--initial-branch=main")
	gitRun(t, origin, "commit", "--allow-empty", "-m", "v1")
	gitRun(t, origin, "commit", "--allow-empty", "-m", "v2 (newer than local main)")
	newer := strings.TrimSpace(mustGitOut(t, origin, "rev-parse", "HEAD"))

	gitRun(t, repo, "remote", "add", "origin", origin)
	gitRun(t, repo, "fetch", "origin", "main:refs/remotes/origin/main")

	ts := newTestServerWith(t, nil)
	label, wt, err := ts.srv.createReviewWorktree(context.Background(), repo, "thread-review-lag", WorkspaceStrategy{Type: workspaceStrategyReview})
	if err != nil {
		t.Fatalf("createReviewWorktree: %v", err)
	}
	head := strings.TrimSpace(mustGitOut(t, wt, "rev-parse", "HEAD"))
	if head == stale {
		t.Fatalf("review worktree is on the stale local main %s; want newer origin/main %s", stale, newer)
	}
	if head != newer {
		t.Fatalf("review worktree HEAD = %s, want origin/main commit %s", head, newer)
	}
	if !strings.Contains(label, "origin/main") && !strings.Contains(label, "main") {
		t.Errorf("label = %q, want it to reference origin/main", label)
	}
}

// TestReviewWorktreeNoRemoteFallsBackToHEAD verifies offline/no-remote repos
// still get a review worktree (graceful fallback to the stale local HEAD).
func TestReviewWorktreeNoRemoteFallsBackToHEAD(t *testing.T) {
	repo := newCommittedRepo(t)
	local := strings.TrimSpace(mustGitOut(t, repo, "rev-parse", "HEAD"))

	ts := newTestServerWith(t, nil)
	_, wt, err := ts.srv.createReviewWorktree(context.Background(), repo, "thread-review-noremote", WorkspaceStrategy{Type: workspaceStrategyReview})
	if err != nil {
		t.Fatalf("createReviewWorktree without remote: %v", err)
	}
	head := strings.TrimSpace(mustGitOut(t, wt, "rev-parse", "HEAD"))
	if head != local {
		t.Fatalf("review worktree HEAD = %s, want local HEAD %s", head, local)
	}
}

// mustGitOut runs git and returns stdout, failing the test on error.
func mustGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=wb-test", "GIT_AUTHOR_EMAIL=wb-test@workbench.local",
		"GIT_COMMITTER_NAME=wb-test", "GIT_COMMITTER_EMAIL=wb-test@workbench.local",
	)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v in %s: %v", args, dir, err)
	}
	return string(out)
}
