package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	agentpolicy "github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

func newLeaseTestServer(t *testing.T, stub *stubModel) *testServer {
	t.Helper()
	if stub == nil {
		return newTestServerWith(t, nil)
	}
	return newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
}

// Helper: create a git project + exclusive worktree thread and return (projectID, threadID, worktreePath).
func createExclusiveWorktreeThread(t *testing.T, h *testServer) (string, string, string) {
	t.Helper()
	repo := newCommittedRepo(t)
	code, proj := h.reqJSON(http.MethodPost, "/api/v1/projects", map[string]any{"path": repo})
	if code != http.StatusCreated {
		t.Fatalf("create project: %d %v", code, proj)
	}
	pid := str(proj, "id")
	code, th := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{
		"title": "trust-lease-thread",
	})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d %v", code, th)
	}
	tid := str(th, "id")
	ws := str(th, "worktree_path")
	if str(th, "workspace_strategy") != storepkg.WorkspaceStrategyWorktree ||
		str(th, "workspace_ownership") != storepkg.WorkspaceOwnershipOwned {
		t.Fatalf("thread workspace = %q/%q, want worktree/owned",
			str(th, "workspace_strategy"), str(th, "workspace_ownership"))
	}
	return pid, tid, ws
}

func makeSessionPolicy(t *testing.T, s *Server, tid, sid, mode, ws, opID, harnessID string) *tieredPolicy {
	t.Helper()
	p := newTieredPolicy(s.decisions, tid, sid, mode, ws,
		func(string, any) {},
		func() string { return "call_test" },
		func(kind string, payload map[string]any) {
			s.event(kind, eventRefs{threadID: tid, sessionID: sid}, payload)
		})
	p.setTrustLeaseContext(
		s.leases,
		opID,
		harnessID,
		s.isConfinedExecRunner(harnessID),
		s.store.GetThread,
		func(tool, rule string, args map[string]any) []LeaseOption {
			curTh, ok := s.store.GetThread(tid)
			if !ok {
				return nil
			}
			return s.eligibleLeaseOptionsForEffect(curTh, harnessID, mode, tool, rule, args)
		},
	)
	return p
}

// TestTrustLeaseEndToEndGrantUseRevokeAndCAS verifies:
//   - Held edit decision exposes server-side lease_options on GET /held
//   - POST .../decision with verdict=approve + grant=worktree_edits_turn
//     activates the lease ONLY after pending-decision CAS succeeds and before
//     releasing the blocked Decide goroutine
//   - A racing second POST returns 409 and never mints a duplicate lease
//   - Subsequent in-worktree edit and write calls auto-approve without blocking,
//     increment use_count, and record bounded usages
//   - DELETE /api/v1/threads/{id}/leases/{lease_id} immediately revokes the
//     lease so the next edit blocks on held approval again
func TestTrustLeaseEndToEndGrantUseRevokeAndCAS(t *testing.T) {
	h := newLeaseTestServer(t, nil)
	_, tid, ws := createExclusiveWorktreeThread(t, h)

	// Seed a file inside the exclusive worktree.
	targetA := filepath.Join(ws, "a.txt")
	targetB := filepath.Join(ws, "b.txt")
	if err := os.WriteFile(targetA, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetB, []byte("world\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const sid = "ses_lease_e2e"
	p := makeSessionPolicy(t, h.srv, tid, sid, modeStandard, ws, defaultLocalOperatorID, harness.NativeID)

	// 1. First edit blocks in Decide.
	dec1Ch := make(chan agentpolicy.Decision, 1)
	go func() {
		d, err := p.Decide(context.Background(), agentpolicy.Effect{
			Kind: agentpolicy.EffectTool,
			Tool: "edit",
			Args: map[string]any{"path": "a.txt", "old_str": "hello", "new_str": "hi"},
		})
		if err != nil {
			t.Errorf("Decide 1 err: %v", err)
			return
		}
		dec1Ch <- d
	}()

	// Wait for the pending decision to appear on GET /held with server-side lease_options.
	var heldRec map[string]any
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
		if code == http.StatusOK {
			if list, _ := body["decisions"].([]any); len(list) > 0 {
				heldRec = list[0].(map[string]any)
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if heldRec == nil {
		t.Fatal("timed out waiting for pending held edit decision")
	}
	did := str(heldRec, "id")
	opts, _ := heldRec["lease_options"].([]any)
	if len(opts) != 1 {
		t.Fatalf("lease_options = %v, want 1 worktree_edits_turn option", heldRec["lease_options"])
	}
	opt0 := opts[0].(map[string]any)
	if str(opt0, "scope") != leaseScopeWorktreeEditsTurn {
		t.Fatalf("lease_options[0].scope = %q, want %q", str(opt0, "scope"), leaseScopeWorktreeEditsTurn)
	}

	// 2. Concurrent double-click POST with grant: exactly one 200 and one 409,
	//    and exactly ONE active lease created (strictly post-CAS).
	type postRes struct {
		code int
		body map[string]any
	}
	resCh := make(chan postRes, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, b := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+did+"/decision", map[string]any{
				"verdict": decisionApprove,
				"grant":   leaseScopeWorktreeEditsTurn,
			})
			resCh <- postRes{code: c, body: b}
		}()
	}
	wg.Wait()
	close(resCh)
	var okCount, conflictCount int
	var leaseID string
	for r := range resCh {
		switch r.code {
		case http.StatusOK:
			okCount++
			if lm, _ := r.body["lease"].(map[string]any); lm != nil {
				leaseID = str(lm, "id")
			}
		case http.StatusConflict:
			conflictCount++
		default:
			t.Fatalf("unexpected status %d: %v", r.code, r.body)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("CAS double-click got ok=%d conflict=%d, want 1 and 1", okCount, conflictCount)
	}
	if leaseID == "" {
		t.Fatal("expected granted lease in 200 decide response")
	}

	// First Decide must now unblock with Allow.
	select {
	case d := <-dec1Ch:
		if d.Verdict != agentpolicy.VerdictAllow {
			t.Fatalf("Decide 1 verdict = %v, want Allow", d.Verdict)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Decide 1 did not unblock after approve+grant")
	}

	// 3. Subsequent in-worktree edit and write auto-approve immediately without blocking!
	ctx2, cancel2 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel2()
	d2, err := p.Decide(ctx2, agentpolicy.Effect{
		Kind: agentpolicy.EffectTool,
		Tool: "edit",
		Args: map[string]any{"path": "b.txt", "old_str": "world", "new_str": "earth"},
	})
	if err != nil || d2.Verdict != agentpolicy.VerdictAllow {
		t.Fatalf("leased edit 2 = (%+v, %v), want Allow", d2, err)
	}
	d3, err := p.Decide(ctx2, agentpolicy.Effect{
		Kind: agentpolicy.EffectTool,
		Tool: "write",
		Args: map[string]any{"path": "sub/new.go", "content": "package sub\n"},
	})
	if err != nil || d3.Verdict != agentpolicy.VerdictAllow {
		t.Fatalf("leased write 3 = (%+v, %v), want Allow", d3, err)
	}

	// 4. GET /api/v1/threads/{id}/leases reports use_count=2 and both usages.
	code, leaseResp := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/leases", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /leases: %d %v", code, leaseResp)
	}
	if leaseResp["eligible"] != true {
		t.Fatalf("eligible = %v, want true", leaseResp["eligible"])
	}
	leases, _ := leaseResp["leases"].([]any)
	if len(leases) != 1 {
		t.Fatalf("active leases len = %d, want 1", len(leases))
	}
	l0 := leases[0].(map[string]any)
	if str(l0, "id") != leaseID {
		t.Fatalf("lease id = %q, want %q", str(l0, "id"), leaseID)
	}
	if got := int(l0["use_count"].(float64)); got != 2 {
		t.Fatalf("use_count = %d, want 2", got)
	}
	usages, _ := l0["usages"].([]any)
	if len(usages) != 2 {
		t.Fatalf("usages len = %d, want 2", len(usages))
	}

	// 5. Revoke lease via DELETE /api/v1/threads/{id}/leases/{lease_id}.
	code, revBody := h.reqJSON(http.MethodDelete, "/api/v1/threads/"+tid+"/leases/"+leaseID, nil)
	if code != http.StatusOK || revBody["revoked"] != true {
		t.Fatalf("DELETE /leases/%s = %d %v", leaseID, code, revBody)
	}

	// Verify leases list is now empty.
	code, leaseResp = h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/leases", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /leases after revoke: %d", code)
	}
	if list, _ := leaseResp["leases"].([]any); len(list) != 0 {
		t.Fatalf("active leases after revoke = %d, want 0", len(list))
	}

	// 6. Immediately after revocation, another in-worktree edit MUST hold again!
	ctxPost, cancelPost := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancelPost()
	dPost, err := p.Decide(ctxPost, agentpolicy.Effect{
		Kind: agentpolicy.EffectTool,
		Tool: "edit",
		Args: map[string]any{"path": "a.txt", "old_str": "hi", "new_str": "bye"},
	})
	if err != nil {
		t.Fatalf("Decide post-revoke err: %v", err)
	}
	if dPost.Verdict != agentpolicy.VerdictDeny || dPost.Reason != "no decision in time" {
		t.Fatalf("post-revoke edit = %+v, want held timeout deny", dPost)
	}
}

// TestTrustLeaseHardContainmentRejections verifies that an active edit lease
// NEVER permits edits to .git/, symlinks escaping the worktree (existing,
// directory, or dangling), sensitive/secret files, companion repos, host_exec,
// push-branch, or open-pull-request, and NEVER offers/accepts lease grants for
// any of them.
func TestTrustLeaseHardContainmentRejections(t *testing.T) {
	h := newLeaseTestServer(t, nil)
	_, tid, ws := createExclusiveWorktreeThread(t, h)

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink file pointing outside worktree.
	symFile := filepath.Join(ws, "escape_file.txt")
	if err := os.Symlink(outsideFile, symFile); err != nil {
		t.Fatal(err)
	}
	// Symlink directory pointing outside worktree.
	symDir := filepath.Join(ws, "escape_dir")
	if err := os.Symlink(outsideDir, symDir); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink pointing outside worktree.
	danglingSym := filepath.Join(ws, "dangling_escape.txt")
	if err := os.Symlink(filepath.Join(outsideDir, "future_file.txt"), danglingSym); err != nil {
		t.Fatal(err)
	}
	// Symlink inside worktree pointing into .git/config.
	symGit := filepath.Join(ws, "sneaky_git")
	if err := os.Symlink(filepath.Join(ws, ".git"), symGit); err != nil {
		t.Fatal(err)
	}
	// Symlink inside worktree pointing to .env.
	envFile := filepath.Join(ws, ".env.local")
	if err := os.WriteFile(envFile, []byte("API_KEY=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symEnv := filepath.Join(ws, "safe_name.txt")
	if err := os.Symlink(envFile, symEnv); err != nil {
		t.Fatal(err)
	}

	// Companion repo directory (attached read-write to the policy).
	companionDir := t.TempDir()
	companionFile := filepath.Join(companionDir, "comp.go")
	if err := os.WriteFile(companionFile, []byte("package comp\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	canonWS, err := canonicalWorktreePath(ws)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "ses_hard_reject"
	h.srv.leases.Grant(leaseGrantSpec{
		ThreadID:      tid,
		SessionID:     sid,
		OperatorID:    defaultLocalOperatorID,
		WorkspacePath: canonWS,
		HarnessID:     harness.NativeID,
		AccessMode:    modeStandard,
		Scope:         leaseScopeWorktreeEditsTurn,
		TTL:           leaseTTLWorktreeEditsTurn,
	}, "d_seed")

	p := makeSessionPolicy(t, h.srv, tid, sid, modeStandard, ws, defaultLocalOperatorID, harness.NativeID)
	p.setCompanionRoots([]harness.CompanionRoot{{Name: "comp", Path: companionDir, Writable: true}})

	rejectedEffects := []struct {
		name string
		eff  agentpolicy.Effect
	}{
		{"git_config", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": ".git/config"}}},
		{"git_file", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "write", Args: map[string]any{"path": ".git", "content": "x"}}},
		{"nested_git", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "write", Args: map[string]any{"path": "sub/.git/hooks/pre-commit", "content": "x"}}},
		{"symlink_file_escape", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "escape_file.txt"}}},
		{"symlink_dir_escape", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "write", Args: map[string]any{"path": "escape_dir/new.txt", "content": "x"}}},
		{"dangling_symlink_escape", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "write", Args: map[string]any{"path": "dangling_escape.txt", "content": "x"}}},
		{"symlink_to_git", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "sneaky_git"}}},
		{"dotenv_file", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": ".env"}}},
		{"dotenv_local", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": ".env.local"}}},
		{"symlink_to_dotenv", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "safe_name.txt"}}},
		{"pem_file", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "write", Args: map[string]any{"path": "certs/server.pem", "content": "x"}}},
		{"key_file", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "write", Args: map[string]any{"path": "tls.key", "content": "x"}}},
		{"id_rsa", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "write", Args: map[string]any{"path": "id_rsa", "content": "x"}}},
		{"companion_repo_edit", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": companionFile}}},
		{"host_exec", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: hostExecToolName, Args: map[string]any{"command": "ls"}}},
		{"push_branch", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "push-branch", Args: map[string]any{}}},
		{"open_pull_request", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "open-pull-request", Args: map[string]any{}}},
		{"shell_git_push", agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "exec", Args: map[string]any{"command": "git push origin HEAD"}}},
	}

	for _, tc := range rejectedEffects {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
			defer cancel()
			d, err := p.Decide(ctx, tc.eff)
			if err != nil {
				t.Fatalf("Decide err: %v", err)
			}
			if d.Verdict == agentpolicy.VerdictAllow {
				t.Fatalf("%s was unexpectedly allowed by active edit lease!", tc.name)
			}
		})
	}

	// Verify use_count is STILL 0 (none of those consumed the lease).
	active := h.srv.leases.ListActive(tid)
	if len(active) != 1 || active[0].UseCount != 0 {
		t.Fatalf("active lease after rejected effects = %+v, want use_count=0", active)
	}

	// Verify granting a lease via POST .../decision on forbidden tools/paths is rejected with 400!
	for _, tc := range []struct {
		name, tool, rule string
		args             map[string]any
	}{
		{"host_exec", hostExecToolName, ruleHostExec, map[string]any{"command": "echo hi"}},
		{"push-branch", "push-branch", rulePushBranch, map[string]any{}},
		{"open-pull-request", "open-pull-request", ruleOpenPullRequest, map[string]any{}},
		{"git_config", "edit", ruleEditInside, map[string]any{"path": ".git/config"}},
		{"dotenv", "edit", ruleEditInside, map[string]any{"path": ".env.local"}},
		{"companion", "edit", ruleEditInside, map[string]any{"path": companionFile}},
		{"dangling_symlink", "write", ruleWriteInside, map[string]any{"path": "dangling_escape.txt", "content": "x"}},
	} {
		rec, _, err := h.srv.decisions.register(tid, sid, modeStandard, tc.tool, tc.args, tierHeld, tc.rule, "hold")
		if err != nil {
			t.Fatal(err)
		}
		code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+rec.ID+"/decision", map[string]any{
			"verdict": decisionApprove,
			"grant":   leaseScopeWorktreeEditsTurn,
		})
		if code != http.StatusBadRequest {
			t.Fatalf("%s grant returned %d (%v), want 400", tc.name, code, body)
		}
		// Decision MUST remain pending after a 400 rejected grant!
		still, _ := h.srv.decisions.get(tid, rec.ID)
		if still.Status != statusPending {
			t.Fatalf("%s decision status = %q after rejected grant, want pending", tc.name, still.Status)
		}
	}
}

// TestTrustLeaseWorkspaceEligibilityAndHandoffExpiry verifies:
//   - Root-bound / non-exclusive workspaces NEVER qualify for trust leases
//   - Worktree handoff revokes any active leases on the thread
func TestTrustLeaseWorkspaceEligibilityAndHandoffExpiry(t *testing.T) {
	h := newLeaseTestServer(t, nil)
	repo := newCommittedRepo(t)
	code, proj := h.reqJSON(http.MethodPost, "/api/v1/projects", map[string]any{"path": repo})
	if code != http.StatusCreated {
		t.Fatalf("create project: %d %v", code, proj)
	}
	pid := str(proj, "id")

	// Create a root-bound thread (workspace_strategy=root, workspace_ownership=root).
	code, rootTh := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{
		"title":              "root-thread",
		"workspace_strategy": map[string]any{"type": storepkg.WorkspaceStrategyRoot},
	})
	if code != http.StatusCreated {
		t.Fatalf("create root thread: %d %v", code, rootTh)
	}
	rootTID := str(rootTh, "id")

	// GET /leases must report eligible=false.
	code, lr := h.reqJSON(http.MethodGet, "/api/v1/threads/"+rootTID+"/leases", nil)
	if code != http.StatusOK || lr["eligible"] != false {
		t.Fatalf("root thread /leases = %d %v, want eligible=false", code, lr)
	}

	// Register a pending edit decision on the root thread -> NO lease_options and grant returns 400.
	rec, _, err := h.srv.decisions.register(rootTID, "ses_root", modeStandard, "edit",
		map[string]any{"path": "README.md"}, tierHeld, ruleEditInside, "file edit")
	if err != nil {
		t.Fatal(err)
	}
	code, heldResp := h.reqJSON(http.MethodGet, "/api/v1/threads/"+rootTID+"/held", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /held: %d", code)
	}
	decs := heldResp["decisions"].([]any)
	if decs[0].(map[string]any)["lease_options"] != nil {
		t.Fatalf("root thread exposed lease_options: %v", decs[0])
	}
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+rootTID+"/held/"+rec.ID+"/decision", map[string]any{
		"verdict": decisionApprove,
		"grant":   leaseScopeWorktreeEditsTurn,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("root thread lease grant = %d %v, want 400", code, body)
	}

	// Seed a synthetic lease on rootTID (to prove worktree handoff clears all
	// active leases on the thread unconditionally).
	h.srv.leases.Grant(leaseGrantSpec{
		ThreadID:      rootTID,
		SessionID:     "ses_root",
		OperatorID:    defaultLocalOperatorID,
		WorkspacePath: str(rootTh, "worktree_path"),
		HarnessID:     harness.NativeID,
		AccessMode:    modeStandard,
		Scope:         leaseScopeWorktreeEditsTurn,
		TTL:           leaseTTLWorktreeEditsTurn,
	}, "d_handoff_test")
	if got := len(h.srv.leases.ListActive(rootTID)); got != 1 {
		t.Fatalf("seeded active leases = %d, want 1", got)
	}

	// Perform worktree handoff -> must revoke active leases!
	code, handoffResp := h.reqJSON(http.MethodPost, "/api/v1/threads/"+rootTID+"/worktree/handoff", map[string]any{
		"branch": "feat/handoff-lease-test",
	})
	if code != http.StatusOK {
		t.Fatalf("worktree handoff = %d %v", code, handoffResp)
	}
	if got := len(h.srv.leases.ListActive(rootTID)); got != 0 {
		t.Fatalf("active leases after worktree handoff = %d, want 0", got)
	}
}

// TestTrustLeaseIsolationAndBinding verifies zero inheritance across threads,
// child threads, mirrored approvals, operators, harnesses, and access modes.
func TestTrustLeaseIsolationAndBinding(t *testing.T) {
	h := newLeaseTestServer(t, nil)
	pid, parentTID, parentWS := createExclusiveWorktreeThread(t, h)
	if err := os.WriteFile(filepath.Join(parentWS, "file.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a sibling thread and a child thread under parentTID.
	code, siblingTh := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{"title": "sibling"})
	if code != http.StatusCreated {
		t.Fatalf("create sibling: %d", code)
	}
	siblingTID := str(siblingTh, "id")
	siblingWS := str(siblingTh, "worktree_path")
	_ = os.WriteFile(filepath.Join(siblingWS, "file.go"), []byte("package s\n"), 0o644)

	childWT := filepath.Join(t.TempDir(), "child-wt")
	_ = os.MkdirAll(childWT, 0o755)
	_ = os.WriteFile(filepath.Join(childWT, "file.go"), []byte("package c\n"), 0o644)
	childTh, err := h.srv.store.CreateThread(Thread{
		ProjectID:          pid,
		ParentThreadID:     &parentTID,
		Title:              "child",
		WorktreePath:       childWT,
		Branch:             "wb/child",
		BaseBranch:         "main",
		WorkspaceStrategy:  storepkg.WorkspaceStrategyWorktree,
		WorkspaceOwnership: storepkg.WorkspaceOwnershipOwned,
		AccessMode:         modeStandard,
		HarnessID:          harness.NativeID,
	})
	if err != nil {
		t.Fatal(err)
	}

	canonParentWS, _ := canonicalWorktreePath(parentWS)
	const sid = "ses_parent"
	h.srv.leases.Grant(leaseGrantSpec{
		ThreadID:      parentTID,
		SessionID:     sid,
		OperatorID:    "user:op_a",
		WorkspacePath: canonParentWS,
		HarnessID:     harness.NativeID,
		AccessMode:    modeStandard,
		Scope:         leaseScopeWorktreeEditsTurn,
		TTL:           leaseTTLWorktreeEditsTurn,
	}, "d_parent")

	// 1. Wrong thread (sibling) MUST NOT match.
	pSibling := makeSessionPolicy(t, h.srv, siblingTID, sid, modeStandard, siblingWS, "user:op_a", harness.NativeID)
	if _, ok := pSibling.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "file.go"}}, ruleEditInside); ok {
		t.Fatal("sibling thread unexpectedly inherited parent's lease")
	}

	// 2. Child thread MUST NOT inherit parent's lease.
	pChild := makeSessionPolicy(t, h.srv, childTh.ID, sid, modeStandard, childWT, "user:op_a", harness.NativeID)
	if _, ok := pChild.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "file.go"}}, ruleEditInside); ok {
		t.Fatal("child thread unexpectedly inherited parent's lease")
	}

	// 3. Mirrored child hold on parent's /held queue MUST NOT expose lease_options
	//    and MUST reject grant=worktree_edits_turn with 400!
	childRec, _, err := h.srv.decisions.register(childTh.ID, "ses_child", modeStandard, "edit",
		map[string]any{"path": "file.go"}, tierHeld, ruleEditInside, "child edit")
	if err != nil {
		t.Fatal(err)
	}
	code, parentHeld := h.reqJSON(http.MethodGet, "/api/v1/threads/"+parentTID+"/held", nil)
	if code != http.StatusOK {
		t.Fatalf("GET parent /held: %d", code)
	}
	for _, raw := range parentHeld["decisions"].([]any) {
		m := raw.(map[string]any)
		if str(m, "id") == childRec.ID && m["lease_options"] != nil {
			t.Fatalf("mirrored child decision exposed lease_options on parent: %v", m)
		}
	}
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentTID+"/held/"+childRec.ID+"/decision", map[string]any{
		"verdict": decisionApprove,
		"grant":   leaseScopeWorktreeEditsTurn,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("grant on mirrored child hold = %d %v, want 400", code, body)
	}

	// 4. Wrong operator MUST NOT match.
	pWrongOp := makeSessionPolicy(t, h.srv, parentTID, sid, modeStandard, parentWS, "user:op_b", harness.NativeID)
	if _, ok := pWrongOp.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "file.go"}}, ruleEditInside); ok {
		t.Fatal("wrong operator unexpectedly matched lease")
	}

	// 5. Wrong harness MUST NOT match.
	pWrongHarness := makeSessionPolicy(t, h.srv, parentTID, sid, modeStandard, parentWS, "user:op_a", "codex-cli")
	if _, ok := pWrongHarness.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "file.go"}}, ruleEditInside); ok {
		t.Fatal("wrong harness unexpectedly matched lease")
	}

	// 6. Wrong access mode MUST NOT match.
	pWrongMode := makeSessionPolicy(t, h.srv, parentTID, sid, modeManaged, parentWS, "user:op_a", harness.NativeID)
	if _, ok := pWrongMode.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "file.go"}}, ruleEditInside); ok {
		t.Fatal("wrong access_mode unexpectedly matched lease")
	}

	// 7. Wrong session MUST NOT match worktree_edits_turn.
	pWrongSession := makeSessionPolicy(t, h.srv, parentTID, "ses_other", modeStandard, parentWS, "user:op_a", harness.NativeID)
	if _, ok := pWrongSession.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "file.go"}}, ruleEditInside); ok {
		t.Fatal("different session unexpectedly matched turn-scoped edit lease")
	}

	// 8. Exact match DOES match!
	pExact := makeSessionPolicy(t, h.srv, parentTID, sid, modeStandard, parentWS, "user:op_a", harness.NativeID)
	if _, ok := pExact.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "file.go"}}, ruleEditInside); !ok {
		t.Fatal("exact matching operator/harness/mode/session/thread should have matched")
	}
}

// TestTrustLeaseLifecycleExpiry verifies:
//   - TTL expiration (15m max for edits) immediately invalidates and emits lease.expired
//   - Turn completion (real stub session completing) immediately expires worktree_edits_turn
//   - PATCH access_mode revokes active leases
//   - Thread archive revokes active leases
func TestTrustLeaseLifecycleExpiry(t *testing.T) {
	// Subtest 1: deterministic TTL expiry via injectable clock.
	t.Run("ttl_expiry", func(t *testing.T) {
		h := newLeaseTestServer(t, nil)
		_, tid, ws := createExclusiveWorktreeThread(t, h)
		_ = os.WriteFile(filepath.Join(ws, "a.go"), []byte("package a\n"), 0o644)

		now := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
		h.srv.leases.now = func() time.Time { return now }

		canonWS, _ := canonicalWorktreePath(ws)
		h.srv.leases.Grant(leaseGrantSpec{
			ThreadID:      tid,
			SessionID:     "ses_ttl",
			OperatorID:    defaultLocalOperatorID,
			WorkspacePath: canonWS,
			HarnessID:     harness.NativeID,
			AccessMode:    modeStandard,
			Scope:         leaseScopeWorktreeEditsTurn,
			TTL:           leaseTTLWorktreeEditsTurn,
		}, "d_ttl")

		p := makeSessionPolicy(t, h.srv, tid, "ses_ttl", modeStandard, ws, defaultLocalOperatorID, harness.NativeID)
		if _, ok := p.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "a.go"}}, ruleEditInside); !ok {
			t.Fatal("expected match before TTL")
		}

		// Advance past 15m TTL -> must immediately expire and stop matching.
		now = now.Add(15*time.Minute + time.Second)
		if _, ok := p.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "a.go"}}, ruleEditInside); ok {
			t.Fatal("expired lease must not match")
		}
		if got := len(h.srv.leases.ListActive(tid)); got != 0 {
			t.Fatalf("active leases after TTL = %d, want 0", got)
		}
	})

	// Subtest 2: real stub turn completion expires turn-scoped lease.
	t.Run("turn_completion_expiry", func(t *testing.T) {
		stub := newStubModel(t, 0,
			scriptedReply{toolCalls: []agent.ToolCall{{
				ID: "call_e1", Type: "function",
				Function: agent.ToolCallFunction{Name: "write", Arguments: `{"path":"one.txt","content":"first\n"}`},
			}}},
			scriptedReply{toolCalls: []agent.ToolCall{{
				ID: "call_e2", Type: "function",
				Function: agent.ToolCallFunction{Name: "write", Arguments: `{"path":"two.txt","content":"second\n"}`},
			}}},
			scriptedReply{content: "done both writes"},
		)
		h := newLeaseTestServer(t, stub)
		_, tid, ws := createExclusiveWorktreeThread(t, h)

		conn := h.dialWS("/api/v1/threads/" + tid + "/events")
		defer conn.Close()
		readWSFrame(t, conn, 5*time.Second) // initial snapshot

		code, sesResp := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{
			"task": "write two files",
			"mode": modeStandard,
		})
		if code != http.StatusAccepted {
			t.Fatalf("start session: %d %v", code, sesResp)
		}

		// Wait for first held_step on WS.
		frames := readUntil(t, conn, "held_step", 5*time.Second)
		var hp payloadHeldStep
		if err := json.Unmarshal(frames[len(frames)-1].Payload, &hp); err != nil {
			t.Fatal(err)
		}
		if len(hp.LeaseOptions) != 1 || hp.LeaseOptions[0].Scope != leaseScopeWorktreeEditsTurn {
			t.Fatalf("WS held_step lease_options = %+v, want worktree_edits_turn", hp.LeaseOptions)
		}

		// Approve with worktree_edits_turn grant -> second write MUST auto-approve and turn finishes!
		code, decResp := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+hp.DecisionID+"/decision", map[string]any{
			"verdict": decisionApprove,
			"grant":   leaseScopeWorktreeEditsTurn,
		})
		if code != http.StatusOK {
			t.Fatalf("decide+grant: %d %v", code, decResp)
		}

		// Wait for session_stopped — the second write ran without blocking!
		afterFrames := readUntil(t, conn, "session_stopped", 5*time.Second)
		seenGranted, seenUsed := false, false
		for _, f := range afterFrames {
			if f.Kind == "lease.granted" {
				seenGranted = true
			}
			if f.Kind == "lease.used" {
				seenUsed = true
			}
		}
		if !seenGranted || !seenUsed {
			t.Fatalf("expected lease.granted & lease.used frames, saw kinds=%v", kinds(afterFrames))
		}
		// Both files landed in the worktree!
		if _, err := os.Stat(filepath.Join(ws, "two.txt")); err != nil {
			t.Fatalf("expected second leased write two.txt to exist: %v", err)
		}
		// After turn ends, turn-scoped lease MUST be expired (0 active leases)!
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if len(h.srv.leases.ListActive(tid)) == 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if got := len(h.srv.leases.ListActive(tid)); got != 0 {
			t.Fatalf("active leases after turn completion = %d, want 0", got)
		}
	})

	// Subtest 3: access_mode change and thread archive revoke active leases.
	t.Run("policy_change_and_archive", func(t *testing.T) {
		h := newLeaseTestServer(t, nil)
		_, tid, ws := createExclusiveWorktreeThread(t, h)
		canonWS, _ := canonicalWorktreePath(ws)

		h.srv.leases.Grant(leaseGrantSpec{
			ThreadID:      tid,
			SessionID:     "ses_p",
			OperatorID:    defaultLocalOperatorID,
			WorkspacePath: canonWS,
			HarnessID:     harness.NativeID,
			AccessMode:    modeStandard,
			Scope:         leaseScopeWorktreeEditsTurn,
			TTL:           leaseTTLWorktreeEditsTurn,
		}, "d_1")

		// PATCH access_mode standard -> managed revokes active leases.
		code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
			"access_mode": modeManaged,
		})
		if code != http.StatusOK {
			t.Fatalf("PATCH thread: %d %v", code, body)
		}
		if got := len(h.srv.leases.ListActive(tid)); got != 0 {
			t.Fatalf("active leases after access_mode change = %d, want 0", got)
		}

		// Re-grant and archive thread -> must revoke.
		h.srv.leases.Grant(leaseGrantSpec{
			ThreadID:      tid,
			SessionID:     "ses_p2",
			OperatorID:    defaultLocalOperatorID,
			WorkspacePath: canonWS,
			HarnessID:     harness.NativeID,
			AccessMode:    modeManaged,
			Scope:         leaseScopeWorktreeEditsTurn,
			TTL:           leaseTTLWorktreeEditsTurn,
		}, "d_2")
		code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/archive", nil)
		if code != http.StatusOK {
			t.Fatalf("archive thread: %d %v", code, body)
		}
		if got := len(h.srv.leases.ListActive(tid)); got != 0 {
			t.Fatalf("active leases after archive = %d, want 0", got)
		}
	})
}

// TestTrustLeaseConfinedTestRunnerGate verifies that confined_test_thread
// leases are NEVER offered or accepted on unconfined host exec, and ONLY work
// for exact clean build/test commands when backed by a verified confined
// runner (docker).
func TestTrustLeaseConfinedTestRunnerGate(t *testing.T) {
	h := newLeaseTestServer(t, nil)
	_, tid, ws := createExclusiveWorktreeThread(t, h)
	if code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": modeManaged}); code != http.StatusOK {
		t.Fatalf("PATCH thread managed: %d %v", code, body)
	}

	// 1. Default host-based (unconfined) execution: NEVER offer or accept test leases!
	recHost, _, err := h.srv.decisions.register(tid, "ses_t1", modeManaged, "exec",
		map[string]any{"command": "go test ./..."}, tierHeld, ruleExecBuilds, "build/test")
	if err != nil {
		t.Fatal(err)
	}
	code, heldResp := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /held: %d", code)
	}
	if heldResp["decisions"].([]any)[0].(map[string]any)["lease_options"] != nil {
		t.Fatalf("unconfined host exec unexpectedly offered test lease_options")
	}
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+recHost.ID+"/decision", map[string]any{
		"verdict": decisionApprove,
		"grant":   leaseScopeConfinedTestThread,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("unconfined host exec accepted test lease grant: %d %v", code, body)
	}

	// 2. Verified confined runner (docker): offered for exact command only!
	h.srv.cfg.ExecSandboxMode = "docker"
	code, heldResp = h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /held docker: %d", code)
	}
	opts, _ := heldResp["decisions"].([]any)[0].(map[string]any)["lease_options"].([]any)
	if len(opts) != 1 || str(opts[0].(map[string]any), "scope") != leaseScopeConfinedTestThread {
		t.Fatalf("confined runner lease_options = %v, want confined_test_thread", opts)
	}
	code, decResp := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+recHost.ID+"/decision", map[string]any{
		"verdict": decisionApprove,
		"grant":   leaseScopeConfinedTestThread,
	})
	if code != http.StatusOK {
		t.Fatalf("confined test lease grant = %d %v", code, decResp)
	}

	// Same session (ses_t1) + exact command matches!
	pSame := makeSessionPolicy(t, h.srv, tid, "ses_t1", modeManaged, ws, defaultLocalOperatorID, harness.NativeID)
	if _, ok := pSame.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "exec", Args: map[string]any{"command": "go test ./..."}}, ruleExecBuilds); !ok {
		t.Fatal("exact confined test command on same session should match active confined_test_thread lease")
	}
	// Cross-session reuse (ses_t2 != ses_t1) MUST be rejected under strict 6-field binding!
	pOtherSession := makeSessionPolicy(t, h.srv, tid, "ses_t2", modeManaged, ws, defaultLocalOperatorID, harness.NativeID)
	if _, ok := pOtherSession.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "exec", Args: map[string]any{"command": "go test ./..."}}, ruleExecBuilds); ok {
		t.Fatal("different session unexpectedly matched confined_test_thread lease")
	}
	// Different command does NOT match!
	if _, ok := pSame.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "exec", Args: map[string]any{"command": "go test -v ./..."}}, ruleExecBuilds); ok {
		t.Fatal("different command unexpectedly matched exact-command confined test lease")
	}
	// Chained shell command does NOT match!
	if _, ok := pSame.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "exec", Args: map[string]any{"command": "go test ./... && rm -rf /tmp/x"}}, ruleExecBuilds); ok {
		t.Fatal("chained command unexpectedly matched confined test lease")
	}
}

// TestTrustLeaseConcurrentRaceSafety hammers Grant, TryUse, ListActive,
// Revoke, and ExpireSession concurrently under `go test -race`.
func TestTrustLeaseConcurrentRaceSafety(t *testing.T) {
	h := newLeaseTestServer(t, nil)
	_, tid, ws := createExclusiveWorktreeThread(t, h)
	if err := os.WriteFile(filepath.Join(ws, "race.go"), []byte("package race\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	canonWS, err := canonicalWorktreePath(ws)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			sid := fmt.Sprintf("ses_race_%d", g%2)
			for i := 0; i < 40; i++ {
				l := h.srv.leases.Grant(leaseGrantSpec{
					ThreadID:      tid,
					SessionID:     sid,
					OperatorID:    defaultLocalOperatorID,
					WorkspacePath: canonWS,
					HarnessID:     harness.NativeID,
					AccessMode:    modeStandard,
					Scope:         leaseScopeWorktreeEditsTurn,
					TTL:           leaseTTLWorktreeEditsTurn,
				}, fmt.Sprintf("d_%d_%d", g, i))
				_, _ = h.srv.leases.TryUse(leaseMatchRequest{
					ThreadID:      tid,
					SessionID:     sid,
					OperatorID:    defaultLocalOperatorID,
					WorkspacePath: ws,
					HarnessID:     harness.NativeID,
					AccessMode:    modeStandard,
					Tool:          "edit",
					Rule:          ruleEditInside,
					Args:          map[string]any{"path": "race.go"},
				})
				_ = h.srv.leases.ListActive(tid)
				if i%5 == 0 {
					_, _ = h.srv.leases.Revoke(tid, l.ID, "race_test")
				}
				if i%11 == 0 {
					h.srv.leases.ExpireSession(tid, sid, "race_turn_end")
				}
			}
		}()
	}
	wg.Wait()
}

// TestTrustLeaseSharedPathResolverAgreement (Fix 1) verifies that lease
// validation and pkg/tools file execution share ResolveWorkspaceTarget and
// agree 100% on workspace-basename prefixed paths and leading/trailing
// whitespace paths (closing any path-resolver drift bypass).
func TestTrustLeaseSharedPathResolverAgreement(t *testing.T) {
	h := newLeaseTestServer(t, nil)
	_, tid, ws := createExclusiveWorktreeThread(t, h)
	canonWS, err := canonicalWorktreePath(ws)
	if err != nil {
		t.Fatal(err)
	}
	wtBase := filepath.Base(ws)

	// Seed files & symlinks inside the exclusive worktree.
	if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "src", "a.go"), []byte("package src\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink at worktree root targeted via "<wt-basename>/escape_link".
	if err := os.Symlink(outsideFile, filepath.Join(ws, "escape_link")); err != nil {
		t.Fatal(err)
	}
	// Whitespace-prefixed symlink at worktree root (" escape_ws") pointing outside.
	if err := os.Symlink(outsideFile, filepath.Join(ws, " escape_ws")); err != nil {
		t.Fatal(err)
	}

	const sid = "ses_path_agree"
	h.srv.leases.Grant(leaseGrantSpec{
		ThreadID:      tid,
		SessionID:     sid,
		OperatorID:    defaultLocalOperatorID,
		WorkspacePath: canonWS,
		HarnessID:     harness.NativeID,
		AccessMode:    modeStandard,
		Scope:         leaseScopeWorktreeEditsTurn,
		TTL:           leaseTTLWorktreeEditsTurn,
	}, "d_path_seed")
	p := makeSessionPolicy(t, h.srv, tid, sid, modeStandard, ws, defaultLocalOperatorID, harness.NativeID)

	// 1. "<wt-basename>/src/a.go": shared resolver maps to <ws>/src/a.go -> allowed
	//    by BOTH lease validation and WriteTool execution, touching the EXACT same file.
	prefixedSafe := wtBase + "/src/a.go"
	target, err := toolpkg.ResolveWorkspaceTarget(ws, prefixedSafe)
	if err != nil {
		t.Fatalf("ResolveWorkspaceTarget(%q): %v", prefixedSafe, err)
	}
	if target != filepath.Join(ws, "src", "a.go") {
		t.Fatalf("ResolveWorkspaceTarget(%q) = %q, want %q", prefixedSafe, target, filepath.Join(ws, "src", "a.go"))
	}
	rel, err := validateLeaseEditPath(canonWS, ws, prefixedSafe)
	if err != nil || rel != "src/a.go" {
		t.Fatalf("validateLeaseEditPath(%q) = (%q, %v), want (src/a.go, nil)", prefixedSafe, rel, err)
	}
	if _, ok := p.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": prefixedSafe}}, ruleEditInside); !ok {
		t.Fatalf("expected %q to match active edit lease", prefixedSafe)
	}
	wt := toolpkg.NewWriteTool(ws)
	if res := wt.Execute(map[string]any{"path": prefixedSafe, "content": "package src // updated\n"}); res.Error != "" {
		t.Fatalf("WriteTool(%q) error: %s", prefixedSafe, res.Error)
	}
	gotBytes, err := os.ReadFile(filepath.Join(ws, "src", "a.go"))
	if err != nil || string(gotBytes) != "package src // updated\n" {
		t.Fatalf("WriteTool did not write canonical target src/a.go: %q err=%v", string(gotBytes), err)
	}

	// 2. Dangerous workspace-basename prefixed paths & whitespace paths MUST be rejected!
	for _, bad := range []string{
		wtBase + "/.env",
		wtBase + "/.env.local",
		wtBase + "/.git/config",
		wtBase + "/escape_link",
		" escape_ws",
		" .env",
		".env ",
		" .git/config",
		"   ",
	} {
		if rel, err := validateLeaseEditPath(canonWS, ws, bad); err == nil {
			t.Errorf("validateLeaseEditPath(%q) unexpectedly succeeded with rel=%q", bad, rel)
		}
		if _, ok := p.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "write", Args: map[string]any{"path": bad, "content": "x"}}, ruleWriteInside); ok {
			t.Errorf("matchTrustLease(%q) unexpectedly allowed forbidden path", bad)
		}
	}

	// 3. Trailing-whitespace safe path: ResolveWorkspaceTarget and validateLeaseEditPath
	//    agree on the exact literal filename (no silent TrimSpace drift!).
	wsFile := "src/spaced.txt "
	resolvedSpaced, err := toolpkg.ResolveWorkspaceTarget(ws, wsFile)
	if err != nil {
		t.Fatalf("ResolveWorkspaceTarget(%q): %v", wsFile, err)
	}
	relSpaced, err := validateLeaseEditPath(canonWS, ws, wsFile)
	if err != nil {
		t.Fatalf("validateLeaseEditPath(%q): %v", wsFile, err)
	}
	if filepath.Join(canonWS, filepath.FromSlash(relSpaced)) != evalNearestAncestor(resolvedSpaced) {
		t.Fatalf("resolver mismatch for %q: lease=%q tool=%q", wsFile, relSpaced, resolvedSpaced)
	}
}

// TestTrustLeasePolicyGenRejectsStaleGrantAndMatch (Fix 2) verifies that
// mutating a thread's access_mode or harness_id bumps the monotonic policyGen
// counter so:
//   - a held decision created before the policy change CANNOT activate a grant
//   - a concurrent post-CAS GrantIfGen with an older policyGen activates nothing
//   - no stale lease can match after policyGen advances
func TestTrustLeasePolicyGenRejectsStaleGrantAndMatch(t *testing.T) {
	h := newLeaseTestServer(t, nil)
	_, tid, ws := createExclusiveWorktreeThread(t, h)
	if err := os.WriteFile(filepath.Join(ws, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Register a held edit decision in standard mode (policyGen == 0).
	genBefore := h.srv.leases.PolicyGen(tid)
	rec, _, err := h.srv.decisions.register(tid, "ses_gen_1", modeStandard, "edit",
		map[string]any{"path": "a.go"}, tierHeld, ruleEditInside, "file edit: a.go")
	if err != nil {
		t.Fatal(err)
	}

	// 2. Operator changes thread access_mode standard -> managed (bumps policyGen).
	code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
		"access_mode": modeManaged,
	})
	if code != http.StatusOK {
		t.Fatalf("PATCH access_mode: %d %v", code, body)
	}
	genAfter := h.srv.leases.PolicyGen(tid)
	if genAfter <= genBefore {
		t.Fatalf("policyGen did not advance on access_mode change: before=%d after=%d", genBefore, genAfter)
	}

	// 3. GET /held must no longer expose lease_options for the stale held decision.
	code, heldResp := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /held: %d", code)
	}
	for _, raw := range heldResp["decisions"].([]any) {
		m := raw.(map[string]any)
		if str(m, "id") == rec.ID && m["lease_options"] != nil {
			t.Fatalf("stale held decision exposed lease_options after access_mode change: %v", m)
		}
	}

	// 4. Stale POST .../decision with grant MUST be rejected with 400 and create 0 leases!
	code, errBody := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+rec.ID+"/decision", map[string]any{
		"verdict": decisionApprove,
		"grant":   leaseScopeWorktreeEditsTurn,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("stale grant after access_mode change = %d %v, want 400", code, errBody)
	}
	if got := len(h.srv.leases.ListActive(tid)); got != 0 {
		t.Fatalf("active leases after rejected stale grant = %d, want 0", got)
	}

	// 5. Direct post-CAS race check: prepare spec at currentGen, bump policyGen
	//    before GrantIfGen -> GrantIfGen MUST refuse activation!
	canonWS, _ := canonicalWorktreePath(ws)
	staleSpec := leaseGrantSpec{
		ThreadID:      tid,
		SessionID:     "ses_gen_2",
		OperatorID:    defaultLocalOperatorID,
		WorkspacePath: canonWS,
		HarnessID:     harness.NativeID,
		AccessMode:    modeManaged,
		Scope:         leaseScopeWorktreeEditsTurn,
		TTL:           leaseTTLWorktreeEditsTurn,
		PolicyGen:     genAfter,
	}
	h.srv.revokeThreadLeases(tid, "policy_changed")
	if _, activated := h.srv.leases.GrantIfGen(staleSpec, "d_race_stale"); activated {
		t.Fatal("GrantIfGen unexpectedly activated lease with stale policyGen")
	}
	if got := len(h.srv.leases.ListActive(tid)); got != 0 {
		t.Fatalf("active leases after stale GrantIfGen = %d, want 0", got)
	}
}

// TestTrustLeaseQueuedTurnPreservesMultiUserOperator (Fix 3) verifies in
// multi-user mode that:
//   - a follow-up turn queued while another turn is running preserves its
//     submitting authenticated operator ("user:<bob>")
//   - another operator ("user:<alice>") is rejected with 403 when attempting to
//     grant a trust lease on bob's queued turn
//   - ONLY bob can grant and revoke the trust lease on bob's queued turn
//   - automation/internal turns in multi-user mode never fall back to "local-operator"
func TestTrustLeaseQueuedTurnPreservesMultiUserOperator(t *testing.T) {
	// Turn 1 runs a held write (blocks so bob can queue Turn 2 while Turn 1 is live).
	// Turn 2 runs TWO writes: write #1 holds for approval, write #2 auto-approves under bob's lease!
	stub := newStubModel(t, 0,
		// Turn 1:
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "call_t1_w1", Type: "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: `{"path":"turn1.txt","content":"t1\n"}`},
		}}},
		scriptedReply{content: "turn 1 done"},
		// Turn 2 (queued by bob):
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "call_t2_w1", Type: "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: `{"path":"turn2_a.txt","content":"a\n"}`},
		}}},
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID: "call_t2_w2", Type: "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: `{"path":"turn2_b.txt","content":"b\n"}`},
		}}},
		scriptedReply{content: "turn 2 done"},
	)

	h := newTestServerWith(t, func(cfg *Config) {
		cfg.SecretKey = "unit-test-secret-key-for-multiuser-leases"
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	// Set up multi-user accounts: owner "alice" and member "bob".
	muserSetup(t, h, "alice", "alice-password-12345")
	aliceTok, _ := login(t, h, "alice", "alice-password-12345", "")
	code, bobUser := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", aliceTok, map[string]any{
		"username": "bob",
		"password": "bob-password-12345",
		"role":     "member",
	})
	if code != http.StatusCreated {
		t.Fatalf("create bob user: %d %v", code, bobUser)
	}
	bobTok, bobInfo := login(t, h, "bob", "bob-password-12345", "")
	bobOpID := "user:" + str(bobInfo, "user_id")

	// Verify multi-user principals NEVER fall back to "local-operator".
	if got := h.srv.resolveSessionOperatorID(context.Background(), automationOrigin{ruleID: "r1"}); got != systemAutomationOpID {
		t.Fatalf("automation principal = %q, want %q", got, systemAutomationOpID)
	}
	if got := h.srv.resolveSessionOperatorID(context.Background(), automationOrigin{}); got != systemInternalOpID {
		t.Fatalf("multi-user internal principal = %q, want %q", got, systemInternalOpID)
	}

	// Create project & exclusive worktree thread as alice.
	repo := newCommittedRepo(t)
	code, proj := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects", aliceTok, map[string]any{"path": repo})
	if code != http.StatusCreated {
		t.Fatalf("create project: %d %v", code, proj)
	}
	pid := str(proj, "id")
	code, th := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects/"+pid+"/threads", aliceTok, map[string]any{"title": "multiuser-queue-lease"})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d %v", code, th)
	}
	tid := str(th, "id")
	ws := str(th, "worktree_path")

	// 1. Alice starts Turn 1 (blocks on write turn1.txt).
	code, t1Resp := reqWithCookies(t, h, http.MethodPost, "/api/v1/threads/"+tid+"/messages", aliceTok, map[string]any{
		"text": "run turn 1",
	})
	if code != http.StatusAccepted {
		t.Fatalf("start turn 1: %d %v", code, t1Resp)
	}

	// Wait for Turn 1's held decision.
	var t1DecID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, body := reqWithCookies(t, h, http.MethodGet, "/api/v1/threads/"+tid+"/held", aliceTok, nil)
		if c == http.StatusOK {
			if list, _ := body["decisions"].([]any); len(list) > 0 {
				m := list[0].(map[string]any)
				if str(m, "status") == statusPending {
					t1DecID = str(m, "id")
					break
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if t1DecID == "" {
		t.Fatal("timed out waiting for Turn 1 held decision")
	}

	// 2. While Turn 1 is paused on hold, BOB queues Turn 2 via POST /messages (mode=queue).
	code, qResp := reqWithCookies(t, h, http.MethodPost, "/api/v1/threads/"+tid+"/messages", bobTok, map[string]any{
		"text": "bob queued turn 2",
		"mode": storepkg.QueueModeQueue,
	})
	if code != http.StatusAccepted || qResp["queued"] != true {
		t.Fatalf("bob queue turn 2: %d %v", code, qResp)
	}

	// 3. Alice approves Turn 1 (without grant) -> Turn 1 finishes and pops Bob's queued Turn 2!
	code, dec1 := reqWithCookies(t, h, http.MethodPost, "/api/v1/threads/"+tid+"/held/"+t1DecID+"/decision", aliceTok, map[string]any{
		"verdict": decisionApprove,
	})
	if code != http.StatusOK {
		t.Fatalf("approve turn 1: %d %v", code, dec1)
	}

	// 4. Wait for Turn 2's held decision (write turn2_a.txt).
	var t2DecID string
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, body := reqWithCookies(t, h, http.MethodGet, "/api/v1/threads/"+tid+"/held", bobTok, nil)
		if c == http.StatusOK {
			if list, _ := body["decisions"].([]any); len(list) > 0 {
				m := list[0].(map[string]any)
				if str(m, "status") == statusPending && str(m, "id") != t1DecID {
					t2DecID = str(m, "id")
					break
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if t2DecID == "" {
		t.Fatal("timed out waiting for Bob's queued Turn 2 held decision")
	}

	// 5. Alice attempting to grant a lease on Bob's queued turn MUST be rejected with 403!
	code, aliceErr := reqWithCookies(t, h, http.MethodPost, "/api/v1/threads/"+tid+"/held/"+t2DecID+"/decision", aliceTok, map[string]any{
		"verdict": decisionApprove,
		"grant":   leaseScopeWorktreeEditsTurn,
	})
	if code != http.StatusForbidden {
		t.Fatalf("alice grant on bob's queued turn = %d %v, want 403", code, aliceErr)
	}

	// 6. Bob (the submitting operator of the queued turn) grants worktree_edits_turn -> 200 OK!
	code, bobDec := reqWithCookies(t, h, http.MethodPost, "/api/v1/threads/"+tid+"/held/"+t2DecID+"/decision", bobTok, map[string]any{
		"verdict": decisionApprove,
		"grant":   leaseScopeWorktreeEditsTurn,
	})
	if code != http.StatusOK {
		t.Fatalf("bob grant on his queued turn = %d %v, want 200", code, bobDec)
	}
	lm, _ := bobDec["lease"].(map[string]any)
	if lm == nil || str(lm, "operator_id") != bobOpID {
		t.Fatalf("granted lease operator_id = %v, want %q", lm, bobOpID)
	}

	// 7. Turn 2's second write (turn2_b.txt) MUST auto-approve under Bob's lease and complete!
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(ws, "turn2_b.txt")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(ws, "turn2_b.txt")); err != nil {
		t.Fatalf("expected bob's leased write turn2_b.txt to auto-approve and land on disk: %v", err)
	}
}

// TestTrustLeasePolicyGenConcurrentBarrier exercises:
//  1. Concurrent policy mutation (PATCH access_mode) against held-decision
//     grant activation and lease matching using an explicit channel barrier,
//     asserting exact outcomes for both requests.
//  2. Deterministic mid-mutation pause inside WithPolicyMutation (strictly
//     between policyGen++ / lease revocation and UpdateThread commit), proving
//     that concurrent decision registration, grant activation, and lease
//     matching block on policyMu and NEVER observe a split (policyGen, Thread)
//     or stamp the new generation onto a stale-mode decision.
//  3. Direct SQLite ListDecisions polling (tomtes.go:1267 pattern) during
//     concurrent decision registration, proving decisionGen is stamped BEFORE
//     RegisterDecision inserts the row into SQLite.
//  4. Merge-back archiving advances policyGen and revokes active leases.
func TestTrustLeasePolicyGenConcurrentBarrier(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "ack"})
	h := newLeaseTestServer(t, stub)
	pid, tid, ws := createExclusiveWorktreeThread(t, h)
	if err := os.WriteFile(filepath.Join(ws, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	canonWS, _ := canonicalWorktreePath(ws)

	// 1. Concurrent HTTP race with explicit outcome assertions.
	for iter := 0; iter < 10; iter++ {
		startMode := modeStandard
		nextMode := modeManaged
		if iter%2 == 1 {
			startMode = modeManaged
			nextMode = modeStandard
		}
		if code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": startMode}); code != http.StatusOK {
			t.Fatalf("iter %d setup PATCH %s: %d %v", iter, startMode, code, body)
		}
		sid := fmt.Sprintf("ses_barrier_%d", iter)
		rec, _, err := h.srv.decisions.register(tid, sid, startMode, "edit",
			map[string]any{"path": "a.go"}, tierHeld, ruleEditInside, "file edit: a.go")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := h.srv.leases.DecisionGen(rec.ID); !ok {
			t.Fatalf("iter %d: decisionGen missing immediately after register", iter)
		}

		ready := make(chan struct{}, 2)
		start := make(chan struct{})
		var (
			patchCode  int
			patchBody  map[string]any
			decideCode int
			decideBody map[string]any
			wg         sync.WaitGroup
		)
		wg.Add(2)

		// Goroutine A: mutate thread access_mode under WithPolicyMutation.
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			patchCode, patchBody = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
				"access_mode": nextMode,
			})
		}()

		// Goroutine B: concurrently attempt to approve+grant on the held decision and match it.
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			decideCode, decideBody = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+rec.ID+"/decision", map[string]any{
				"verdict": decisionApprove,
				"grant":   leaseScopeWorktreeEditsTurn,
			})
			p := makeSessionPolicy(t, h.srv, tid, sid, startMode, ws, defaultLocalOperatorID, harness.NativeID)
			_, _ = p.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "a.go"}}, ruleEditInside)
		}()

		<-ready
		<-ready
		close(start)
		wg.Wait()

		if patchCode != http.StatusOK {
			t.Fatalf("iter %d: PATCH access_mode=%s failed: %d %v", iter, nextMode, patchCode, patchBody)
		}
		if decideCode != http.StatusBadRequest && decideCode != http.StatusOK {
			t.Fatalf("iter %d: unexpected decision status %d %v (want 400 or 200)", iter, decideCode, decideBody)
		}
		if decideCode == http.StatusBadRequest && decideBody["lease"] != nil {
			t.Fatalf("iter %d: rejected decision returned a lease: %v", iter, decideBody)
		}

		// After the policy mutation has settled, NO lease bound to startMode may
		// remain active or match, regardless of which goroutine won the barrier!
		if active := h.srv.leases.ListActive(tid); len(active) != 0 {
			t.Fatalf("iter %d: stale lease(s) survived concurrent PATCH %s->%s: %+v", iter, startMode, nextMode, active)
		}
		pStale := makeSessionPolicy(t, h.srv, tid, sid, startMode, ws, defaultLocalOperatorID, harness.NativeID)
		if _, ok := pStale.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "a.go"}}, ruleEditInside); ok {
			t.Fatalf("iter %d: stale %s policy matched after PATCH to %s", iter, startMode, nextMode)
		}
	}

	// 2. Deterministic mid-mutation barrier: pause PATCH strictly AFTER
	//    policyGen++ & lease revocation and strictly BEFORE UpdateThread commits.
	if code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": modeStandard}); code != http.StatusOK {
		t.Fatalf("setup PATCH standard: %d %v", code, body)
	}
	recMid, _, err := h.srv.decisions.register(tid, "ses_mid_grant", modeStandard, "edit",
		map[string]any{"path": "a.go"}, tierHeld, ruleEditInside, "file edit: a.go")
	if err != nil {
		t.Fatal(err)
	}
	h.srv.leases.Grant(leaseGrantSpec{
		ThreadID:      tid,
		SessionID:     "ses_mid_active",
		OperatorID:    defaultLocalOperatorID,
		WorkspacePath: canonWS,
		HarnessID:     harness.NativeID,
		AccessMode:    modeStandard,
		Scope:         leaseScopeWorktreeEditsTurn,
		TTL:           leaseTTLWorktreeEditsTurn,
	}, "d_mid_seed")

	enteredMid := make(chan struct{})
	releaseMid := make(chan struct{})
	var midOnce sync.Once
	h.srv.leases.testAfterRevokeBeforeMutate = func(mutTID string) {
		if mutTID == tid {
			midOnce.Do(func() {
				close(enteredMid)
				<-releaseMid
			})
		}
	}

	patchDone := make(chan int, 1)
	go func() {
		code, _ := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": modeManaged})
		patchDone <- code
	}()
	<-enteredMid

	// While PATCH holds policyMu.Lock() between policyGen++ and UpdateThread,
	// launch concurrent stale-mode register, grant activation, and TryUse.
	// None may complete before releaseMid closes, and NONE may succeed with
	// stale modeStandard under the new generation!
	var (
		staleRegRec *DecisionRecord
		staleRegErr error
		midDecCode  int
		midDecBody  map[string]any
		midMatched  bool
		regDone     = make(chan struct{})
		decDone     = make(chan struct{})
		matchDone   = make(chan struct{})
	)
	go func() {
		defer close(regDone)
		staleRegRec, _, staleRegErr = h.srv.decisions.register(tid, "ses_stale_mid", modeStandard, "edit",
			map[string]any{"path": "a.go"}, tierHeld, ruleEditInside, "file edit: a.go")
	}()
	go func() {
		defer close(decDone)
		midDecCode, midDecBody = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+recMid.ID+"/decision", map[string]any{
			"verdict": decisionApprove,
			"grant":   leaseScopeWorktreeEditsTurn,
		})
	}()
	go func() {
		defer close(matchDone)
		pMid := makeSessionPolicy(t, h.srv, tid, "ses_mid_active", modeStandard, ws, defaultLocalOperatorID, harness.NativeID)
		_, midMatched = pMid.matchTrustLease(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": "a.go"}}, ruleEditInside)
	}()

	time.Sleep(25 * time.Millisecond)
	select {
	case <-regDone:
		t.Fatal("stale register bypassed policyMu during WithPolicyMutation")
	case <-decDone:
		t.Fatal("grant decision bypassed policyMu during WithPolicyMutation")
	case <-matchDone:
		t.Fatal("TryUse bypassed policyMu during WithPolicyMutation")
	default:
	}

	close(releaseMid)
	if code := <-patchDone; code != http.StatusOK {
		t.Fatalf("mid-barrier PATCH managed = %d, want 200", code)
	}
	<-regDone
	<-decDone
	<-matchDone
	h.srv.leases.testAfterRevokeBeforeMutate = nil

	if staleRegErr != nil {
		t.Fatalf("stale register err: %v", staleRegErr)
	}
	// Stale-mode decision registered after PATCH committed MUST NOT receive a valid decisionGen.
	if _, hasGen := h.srv.leases.DecisionGen(staleRegRec.ID); hasGen {
		t.Fatalf("stale modeStandard decision %s was stamped with new policyGen after PATCH->managed", staleRegRec.ID)
	}
	if code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+staleRegRec.ID+"/decision", map[string]any{
		"verdict": decisionApprove,
		"grant":   leaseScopeWorktreeEditsTurn,
	}); code != http.StatusBadRequest {
		t.Fatalf("grant on stale-mode decision = %d %v, want 400", code, body)
	}
	if midDecCode != http.StatusBadRequest {
		t.Fatalf("concurrent grant on pre-mutation decision = %d %v, want 400", midDecCode, midDecBody)
	}
	if midMatched {
		t.Fatal("concurrent TryUse matched stale lease during WithPolicyMutation")
	}
	if active := h.srv.leases.ListActive(tid); len(active) != 0 {
		t.Fatalf("active leases after mid-barrier PATCH = %+v, want none", active)
	}

	// 3. Direct SQLite reader (tomtes.go:getTomteDetail pattern) polling
	//    store.ListDecisions(tid) MUST NEVER observe a pending decision before
	//    its decisionGen is recorded!
	stopPoll := make(chan struct{})
	pollErr := make(chan error, 1)
	go func() {
		seen := map[string]bool{}
		for {
			select {
			case <-stopPoll:
				pollErr <- nil
				return
			default:
				for _, d := range h.srv.store.ListDecisions(tid) {
					if d.Status != statusPending || d.Mode != modeManaged || seen[d.ID] {
						continue
					}
					if _, ok := h.srv.leases.DecisionGen(d.ID); !ok {
						pollErr <- fmt.Errorf("direct SQLite reader observed pending decision %s before decisionGen was recorded", d.ID)
						return
					}
					seen[d.ID] = true
				}
			}
		}
	}()
	for i := 0; i < 20; i++ {
		if _, _, err := h.srv.decisions.register(tid, fmt.Sprintf("ses_direct_%d", i), modeManaged, "edit",
			map[string]any{"path": "a.go"}, tierHeld, ruleEditInside, "file edit: a.go"); err != nil {
			t.Fatal(err)
		}
	}
	close(stopPoll)
	if err := <-pollErr; err != nil {
		t.Fatal(err)
	}

	// 4. Verify merge-back with archive_source=true advances policyGen and revokes active leases.
	code, targetTh := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{"title": "merge-target"})
	if code != http.StatusCreated {
		t.Fatalf("create merge target: %d %v", code, targetTh)
	}
	targetTID := str(targetTh, "id")
	code, srcTh := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{"title": "merge-src"})
	if code != http.StatusCreated {
		t.Fatalf("create merge src: %d %v", code, srcTh)
	}
	srcTID := str(srcTh, "id")
	srcWS := str(srcTh, "worktree_path")
	srcCanon, _ := canonicalWorktreePath(srcWS)
	genBeforeMerge := h.srv.leases.PolicyGen(srcTID)
	h.srv.leases.Grant(leaseGrantSpec{
		ThreadID:      srcTID,
		SessionID:     "ses_merge_src",
		OperatorID:    defaultLocalOperatorID,
		WorkspacePath: srcCanon,
		HarnessID:     harness.NativeID,
		AccessMode:    modeStandard,
		Scope:         leaseScopeWorktreeEditsTurn,
		TTL:           leaseTTLWorktreeEditsTurn,
	}, "d_merge_src")
	if got := len(h.srv.leases.ListActive(srcTID)); got != 1 {
		t.Fatalf("expected 1 active lease before merge-back archive, got %d", got)
	}
	code, mbResp := h.reqJSON(http.MethodPost, "/api/v1/threads/"+srcTID+"/merge-back", map[string]any{
		"target_thread_id": targetTID,
		"summary":          "done",
		"archive_source":   true,
	})
	if code != http.StatusOK {
		t.Fatalf("merge-back: %d %v", code, mbResp)
	}
	if h.srv.leases.PolicyGen(srcTID) <= genBeforeMerge {
		t.Fatalf("policyGen did not advance on merge-back archive")
	}
	if got := len(h.srv.leases.ListActive(srcTID)); got != 0 {
		t.Fatalf("active leases after merge-back archive = %d, want 0", got)
	}
}

// TestTrustLeaseQueuedImmediatePopAndPromotedSteer verifies:
//   - Concurrent enqueue + immediate pop under -race NEVER observes a missing
//     submitting operator identity (atomic under queueOpMu)
//   - Promoting a queued item to steer (POST .../queue/{id}/promote) preserves
//     its submitting operator identity when the turn finishes before consuming it
func TestTrustLeaseQueuedImmediatePopAndPromotedSteer(t *testing.T) {
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.SecretKey = "unit-test-secret-key-for-queue-race"
	})
	muserSetup(t, h, "alice", "alice-password-12345")
	aliceTok, _ := login(t, h, "alice", "alice-password-12345", "")
	code, bobUser := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", aliceTok, map[string]any{
		"username": "bob",
		"password": "bob-password-12345",
		"role":     "member",
	})
	if code != http.StatusCreated {
		t.Fatalf("create bob: %d %v", code, bobUser)
	}
	bobTok, bobInfo := login(t, h, "bob", "bob-password-12345", "")
	bobOpID := "user:" + str(bobInfo, "user_id")

	repo := newCommittedRepo(t)
	code, proj := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects", aliceTok, map[string]any{"path": repo})
	if code != http.StatusCreated {
		t.Fatalf("create project: %d %v", code, proj)
	}
	code, th := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", aliceTok, map[string]any{"title": "queue-race"})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d %v", code, th)
	}
	tid := str(th, "id")

	// 1. Concurrent enqueue + immediate pop stress under -race: every single
	//    popped item MUST carry its exact submitting operator identity (zero misses!).
	const totalItems = 40
	var popWG sync.WaitGroup
	poppedCount := 0
	var popMu sync.Mutex
	doneEnqueue := make(chan struct{})

	popWG.Add(1)
	go func() {
		defer popWG.Done()
		for {
			qm, opID, ok, err := h.srv.popNextQueuedMessageWithOperator(tid)
			if err != nil {
				t.Errorf("popNextQueuedMessageWithOperator: %v", err)
				return
			}
			if ok {
				if opID != bobOpID {
					t.Errorf("immediate pop for %s lost operator identity: got %q, want %q", qm.ID, opID, bobOpID)
				}
				popMu.Lock()
				poppedCount++
				popMu.Unlock()
				continue
			}
			select {
			case <-doneEnqueue:
				// Final drain after all enqueues finished.
				for {
					qm2, opID2, ok2, err2 := h.srv.popNextQueuedMessageWithOperator(tid)
					if err2 != nil || !ok2 {
						return
					}
					if opID2 != bobOpID {
						t.Errorf("drain pop for %s lost operator identity: got %q, want %q", qm2.ID, opID2, bobOpID)
					}
					popMu.Lock()
					poppedCount++
					popMu.Unlock()
				}
			default:
				time.Sleep(time.Millisecond)
			}
		}
	}()

	for i := 0; i < totalItems; i++ {
		if _, err := h.srv.enqueueQueuedMessage(tid, fmt.Sprintf("msg %d", i), storepkg.QueueModeQueue, bobOpID); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	close(doneEnqueue)
	popWG.Wait()
	if poppedCount != totalItems {
		t.Fatalf("poppedCount = %d, want %d", poppedCount, totalItems)
	}

	// 2. Promoted steer preserves submitting operator identity when popped at turn end.
	code, enq := reqWithCookies(t, h, http.MethodPost, "/api/v1/threads/"+tid+"/queue", bobTok, map[string]any{
		"text": "bob promoted steer follow-up",
		"mode": storepkg.QueueModeQueue,
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /queue: %d %v", code, enq)
	}
	qid := str(enq, "id")
	code, prom := reqWithCookies(t, h, http.MethodPost, "/api/v1/threads/"+tid+"/queue/"+qid+"/promote", bobTok, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /queue/%s/promote: %d %v", qid, code, prom)
	}
	popped, poppedOp, ok, err := h.srv.popNextQueuedMessageWithOperator(tid)
	if err != nil || !ok {
		t.Fatalf("pop promoted steer = (%+v, %q, %v, %v), want ok", popped, poppedOp, ok, err)
	}
	if popped.ID != qid {
		t.Fatalf("popped id = %q, want %q", popped.ID, qid)
	}
	if poppedOp != bobOpID {
		t.Fatalf("promoted steer operator identity = %q, want %q", poppedOp, bobOpID)
	}
}

// TestTrustLeaseFailedLaunchRestorePreservesOperatorUnderRace verifies that
// failed-launch queue restoration (both loops_http.go startLoopTurn and
// sessions.go deliverQueuedFollowUp) atomically restores the pending item AND
// its submitting operator identity under s.queueOpMu so no concurrent pop or
// claim can ever observe the restored item without its operator identity.
func TestTrustLeaseFailedLaunchRestorePreservesOperatorUnderRace(t *testing.T) {
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.SecretKey = "unit-test-secret-key-for-restore-race"
		cfg.InferenceURL = "http://127.0.0.1:1"
		cfg.InferenceAPIKey = "test-key"
	})
	muserSetup(t, h, "alice", "alice-password-12345")
	aliceTok, _ := login(t, h, "alice", "alice-password-12345", "")
	code, bobUser := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", aliceTok, map[string]any{
		"username": "bob",
		"password": "bob-password-12345",
		"role":     "member",
	})
	if code != http.StatusCreated {
		t.Fatalf("create bob: %d %v", code, bobUser)
	}
	_, bobInfo := login(t, h, "bob", "bob-password-12345", "")
	bobOpID := "user:" + str(bobInfo, "user_id")

	repo := newCommittedRepo(t)
	code, proj := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects", aliceTok, map[string]any{"path": repo})
	if code != http.StatusCreated {
		t.Fatalf("create project: %d %v", code, proj)
	}
	code, th := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", aliceTok, map[string]any{"title": "restore-race"})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d %v", code, th)
	}
	tid := str(th, "id")

	// 1. Direct concurrent restore vs racing pop + claim under -race (30 iterations).
	for i := 0; i < 30; i++ {
		qm, err := h.srv.enqueueQueuedMessage(tid, fmt.Sprintf("restore-item-%d", i), storepkg.QueueModeQueue, bobOpID)
		if err != nil {
			t.Fatalf("iter %d enqueue: %v", i, err)
		}
		claimed, claimedOp, ok, err := h.srv.claimQueuedMessageWithOperator(qm.ID)
		if err != nil || !ok || claimedOp != bobOpID {
			t.Fatalf("iter %d claim = (%+v, %q, %v, %v), want ok with %q", i, claimed, claimedOp, ok, err, bobOpID)
		}

		ready := make(chan struct{}, 3)
		start := make(chan struct{})
		gotCh := make(chan string, 2)
		var wg sync.WaitGroup
		wg.Add(3)

		// Goroutine 1: atomically restore item + operator identity under queueOpMu.
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			restored, rok, rerr := h.srv.restoreQueuedMessageWithOperator(tid, claimed.ID, automationOrigin{}, bobOpID)
			if rerr != nil || !rok || restored.ID != claimed.ID {
				t.Errorf("iter %d restore = (%+v, %v, %v), want ok", i, restored, rok, rerr)
			}
		}()

		// Goroutine 2: racing popNextQueuedMessageWithOperator.
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			for tries := 0; tries < 200; tries++ {
				p, op, pok, perr := h.srv.popNextQueuedMessageWithOperator(tid)
				if perr != nil {
					t.Errorf("iter %d racing pop err: %v", i, perr)
					return
				}
				if pok {
					if p.ID == claimed.ID {
						gotCh <- op
					}
					return
				}
				time.Sleep(100 * time.Microsecond)
			}
		}()

		// Goroutine 3: racing claimQueuedMessageWithOperator.
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			for tries := 0; tries < 200; tries++ {
				c, op, cok, cerr := h.srv.claimQueuedMessageWithOperator(claimed.ID)
				if cerr != nil {
					t.Errorf("iter %d racing claim err: %v", i, cerr)
					return
				}
				if cok {
					if c.ID == claimed.ID {
						gotCh <- op
					}
					return
				}
				time.Sleep(100 * time.Microsecond)
			}
		}()

		<-ready
		<-ready
		<-ready
		close(start)
		wg.Wait()
		close(gotCh)

		claimedCount := 0
		for op := range gotCh {
			claimedCount++
			if op != bobOpID {
				t.Fatalf("iter %d: concurrent pop/claim after restore lost operator identity: got %q, want %q", i, op, bobOpID)
			}
		}
		if claimedCount != 1 {
			t.Fatalf("iter %d: expected exactly 1 racer to claim restored item, got %d", i, claimedCount)
		}
	}

	// 2. End-to-end loops_http.go startLoopTurn failed-launch restore path
	//    racing a concurrent popper.
	releaseGit, err := h.srv.acquireGitBusy(tid, "merge-to-base")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseGit()

	for i := 0; i < 10; i++ {
		text := fmt.Sprintf("loop-failed-launch-%d", i)
		qm, err := h.srv.enqueueQueuedMessage(tid, text, storepkg.QueueModeQueue, bobOpID)
		if err != nil {
			t.Fatalf("loop iter %d enqueue: %v", i, err)
		}
		peeks := &loopQueuePeeks{}
		peeked, err := h.srv.loopNextQueueItem(tid, peeks)
		if err != nil || peeked == nil || peeked.ID != qm.ID {
			t.Fatalf("loop iter %d peek = (%+v, %v), want %s", i, peeked, err, qm.ID)
		}

		// Wait until startLoopTurn has claimed qm (status == delivered) or
		// finished restoring, then hammer popNextQueuedMessageWithOperator
		// right as startLoopTurn hits gitBusy and restores the item under queueOpMu.
		popDone := make(chan string, 1)
		stopPop := make(chan struct{})
		startDone := make(chan struct{})
		go func() {
			for {
				if cur, ok := h.srv.store.GetQueuedMessage(qm.ID); ok && cur.Status == storepkg.QueueStatusDelivered {
					break
				}
				select {
				case <-startDone:
					goto popLoop
				case <-stopPop:
					return
				default:
					time.Sleep(50 * time.Microsecond)
				}
			}
		popLoop:
			for {
				select {
				case <-stopPop:
					return
				default:
					p, op, ok, perr := h.srv.popNextQueuedMessageWithOperator(tid)
					if perr == nil && ok && p.ID == qm.ID {
						popDone <- op
						return
					}
					time.Sleep(100 * time.Microsecond)
				}
			}
		}()

		_, runErr := h.srv.startLoopTurn(context.Background(), tid, text, peeks)
		close(startDone)
		if runErr == nil {
			close(stopPop)
			t.Fatalf("loop iter %d: expected startLoopTurn to fail while gitBusy is held", i)
		}
		select {
		case gotOp := <-popDone:
			if gotOp != bobOpID {
				t.Fatalf("loop iter %d: concurrent pop after startLoopTurn restore lost operator identity: got %q, want %q", i, gotOp, bobOpID)
			}
		case <-time.After(2 * time.Second):
			close(stopPop)
			t.Fatalf("loop iter %d: restored item was never popped", i)
		}
	}

	// 3. End-to-end sessions.go deliverQueuedFollowUp refusal requeue path
	//    racing a concurrent popper.
	qmSess, err := h.srv.enqueueQueuedMessage(tid, "session-refusal-requeue", storepkg.QueueModeQueue, bobOpID)
	if err != nil {
		t.Fatal(err)
	}
	poppedSess, opSess, ok, err := h.srv.popNextQueuedMessageWithOperator(tid)
	if err != nil || !ok || poppedSess.ID != qmSess.ID || opSess != bobOpID {
		t.Fatalf("initial session pop = (%+v, %q, %v, %v)", poppedSess, opSess, ok, err)
	}
	sessPopDone := make(chan string, 1)
	stopSessPop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopSessPop:
				return
			default:
				p, op, pok, perr := h.srv.popNextQueuedMessageWithOperator(tid)
				if perr == nil && pok && p.ID == qmSess.ID {
					sessPopDone <- op
					return
				}
				time.Sleep(100 * time.Microsecond)
			}
		}
	}()
	h.srv.deliverQueuedFollowUp(tid, "s_prev", poppedSess, opSess)
	select {
	case gotOp := <-sessPopDone:
		if gotOp != bobOpID {
			t.Fatalf("session refusal requeue lost operator identity: got %q, want %q", gotOp, bobOpID)
		}
	case <-time.After(2 * time.Second):
		close(stopSessPop)
		t.Fatal("session refusal requeued item was never popped")
	}
}

// TestTrustLeaseConcurrentTitlePatchNeverClobbersPolicyPatch verifies that
// serializing the entire PATCH /threads/{id} read-modify-write under policyMu
// prevents a concurrent title-only PATCH from overwriting a committed
// access_mode change without advancing policyGen.
func TestTrustLeaseConcurrentTitlePatchNeverClobbersPolicyPatch(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "ack"})
	h := newLeaseTestServer(t, stub)
	_, tid, ws := createExclusiveWorktreeThread(t, h)
	canonWS, _ := canonicalWorktreePath(ws)

	// 1. Concurrent title-only PATCH vs access_mode PATCH stress (20 iterations).
	for iter := 0; iter < 20; iter++ {
		startMode := modeStandard
		nextMode := modeManaged
		if iter%2 == 1 {
			startMode = modeManaged
			nextMode = modeStandard
		}
		if code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": startMode}); code != http.StatusOK {
			t.Fatalf("iter %d setup PATCH %s: %d %v", iter, startMode, code, body)
		}
		genBefore := h.srv.leases.PolicyGen(tid)
		h.srv.leases.Grant(leaseGrantSpec{
			ThreadID:      tid,
			SessionID:     fmt.Sprintf("ses_clobber_%d", iter),
			OperatorID:    defaultLocalOperatorID,
			WorkspacePath: canonWS,
			HarnessID:     harness.NativeID,
			AccessMode:    startMode,
			Scope:         leaseScopeWorktreeEditsTurn,
			TTL:           leaseTTLWorktreeEditsTurn,
		}, fmt.Sprintf("d_clobber_%d", iter))

		wantTitle := fmt.Sprintf("renamed-title-%d", iter)
		ready := make(chan struct{}, 2)
		start := make(chan struct{})
		var (
			titleCode  int
			policyCode int
			wg         sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			titleCode, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
				"title": wantTitle,
			})
		}()
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			policyCode, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
				"access_mode": nextMode,
			})
		}()
		<-ready
		<-ready
		close(start)
		wg.Wait()

		if titleCode != http.StatusOK || policyCode != http.StatusOK {
			t.Fatalf("iter %d: titleCode=%d policyCode=%d, want 200/200", iter, titleCode, policyCode)
		}
		gotTh, ok := h.srv.store.GetThread(tid)
		if !ok {
			t.Fatalf("iter %d: thread vanished", iter)
		}
		if gotTh.AccessMode != nextMode {
			t.Fatalf("iter %d: title-only PATCH clobbered access_mode: got %q, want %q", iter, gotTh.AccessMode, nextMode)
		}
		if gotTh.Title != wantTitle {
			t.Fatalf("iter %d: policy PATCH clobbered title: got %q, want %q", iter, gotTh.Title, wantTitle)
		}
		if h.srv.leases.PolicyGen(tid) <= genBefore {
			t.Fatalf("iter %d: policyGen did not advance", iter)
		}
		if active := h.srv.leases.ListActive(tid); len(active) != 0 {
			t.Fatalf("iter %d: stale lease survived policy PATCH: %+v", iter, active)
		}
	}

	// 2. Deterministic mid-mutation barrier: pause access_mode PATCH inside
	//    policyMu right before UpdateThread, launch a title-only PATCH, and
	//    verify the title-only PATCH blocks until UpdateThread commits and then
	//    preserves the new access_mode.
	if code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": modeStandard}); code != http.StatusOK {
		t.Fatalf("setup standard: %d %v", code, body)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h.srv.leases.testAfterRevokeBeforeMutate = func(mutTID string) {
		if mutTID == tid {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	}
	policyDone := make(chan int, 1)
	go func() {
		code, _ := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": modeManaged})
		policyDone <- code
	}()
	<-entered

	titleDone := make(chan int, 1)
	go func() {
		code, _ := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"title": "barrier-title"})
		titleDone <- code
	}()

	time.Sleep(25 * time.Millisecond)
	select {
	case code := <-titleDone:
		t.Fatalf("title-only PATCH bypassed policyMu during policy PATCH (status %d)", code)
	default:
	}

	close(release)
	if code := <-policyDone; code != http.StatusOK {
		t.Fatalf("policy PATCH = %d, want 200", code)
	}
	if code := <-titleDone; code != http.StatusOK {
		t.Fatalf("title PATCH = %d, want 200", code)
	}
	h.srv.leases.testAfterRevokeBeforeMutate = nil

	finalTh, ok := h.srv.store.GetThread(tid)
	if !ok {
		t.Fatal("thread vanished")
	}
	if finalTh.AccessMode != modeManaged || finalTh.Title != "barrier-title" {
		t.Fatalf("final thread = (mode=%q, title=%q), want (mode=%q, title=%q)",
			finalTh.AccessMode, finalTh.Title, modeManaged, "barrier-title")
	}
}

// TestTrustLeaseFailedLoopClaimPreservesRestoredOperatorIdentity verifies that
// when loops_http.go startLoopTurn loses a queue claim (case !found), it NEVER
// deletes the winning/restoring consumer's submitting operator identity.
func TestTrustLeaseFailedLoopClaimPreservesRestoredOperatorIdentity(t *testing.T) {
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.SecretKey = "unit-test-secret-key-for-lost-claim"
		cfg.InferenceURL = "http://127.0.0.1:1"
		cfg.InferenceAPIKey = "test-key"
	})
	muserSetup(t, h, "alice", "alice-password-12345")
	aliceTok, _ := login(t, h, "alice", "alice-password-12345", "")
	code, bobUser := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", aliceTok, map[string]any{
		"username": "bob",
		"password": "bob-password-12345",
		"role":     "member",
	})
	if code != http.StatusCreated {
		t.Fatalf("create bob: %d %v", code, bobUser)
	}
	_, bobInfo := login(t, h, "bob", "bob-password-12345", "")
	bobOpID := "user:" + str(bobInfo, "user_id")

	repo := newCommittedRepo(t)
	code, proj := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects", aliceTok, map[string]any{"path": repo})
	if code != http.StatusCreated {
		t.Fatalf("create project: %d %v", code, proj)
	}
	code, th := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", aliceTok, map[string]any{"title": "lost-claim-race"})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d %v", code, th)
	}
	tid := str(th, "id")

	// 1. Deterministic check: when startLoopTurn hits `case !found:` (claim lost
	//    because another consumer already delivered/owns the item), it MUST NOT
	//    delete an existing operator-identity entry for that item.
	qmDet, err := h.srv.enqueueQueuedMessage(tid, "deterministic-lost-claim", storepkg.QueueModeQueue, bobOpID)
	if err != nil {
		t.Fatal(err)
	}
	peeksDet := &loopQueuePeeks{}
	if peeked, err := h.srv.loopNextQueueItem(tid, peeksDet); err != nil || peeked == nil || peeked.ID != qmDet.ID {
		t.Fatalf("deterministic peek = (%+v, %v), want %s", peeked, err, qmDet.ID)
	}
	if _, _, ok, err := h.srv.claimQueuedMessageWithOperator(qmDet.ID); err != nil || !ok {
		t.Fatalf("deterministic claim failed: ok=%v err=%v", ok, err)
	}
	// Simulate another consumer re-associating bobOpID (e.g. mid-restore) while
	// startLoopTurn runs its losing claim branch (`!found`).
	h.srv.setQueueOperator(qmDet.ID, tid, bobOpID)
	_, detErr := h.srv.startLoopTurn(context.Background(), tid, "deterministic-lost-claim", peeksDet)
	if detErr == nil || !strings.Contains(detErr.Error(), "no longer pending") {
		t.Fatalf("deterministic lost claim err = %v, want 'no longer pending'", detErr)
	}
	if gotOp := h.srv.takeQueueOperator(qmDet.ID); gotOp != bobOpID {
		t.Fatalf("losing startLoopTurn wiped operator identity on !found: got %q, want %q", gotOp, bobOpID)
	}

	// 2. Concurrent race (30 iterations under -race): race a stale loop peek
	//    against a winning consumer restoring the item + bobOpID under queueOpMu
	//    (with gitBusy held so even if the loop wins post-restore, launch fails
	//    synchronously and restores under queueOpMu).
	releaseGit, err := h.srv.acquireGitBusy(tid, "merge-to-base")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseGit()

	for iter := 0; iter < 30; iter++ {
		text := fmt.Sprintf("lost-claim-item-%d", iter)
		qm, err := h.srv.enqueueQueuedMessage(tid, text, storepkg.QueueModeQueue, bobOpID)
		if err != nil {
			t.Fatalf("iter %d enqueue: %v", iter, err)
		}
		peeks := &loopQueuePeeks{}
		peeked, err := h.srv.loopNextQueueItem(tid, peeks)
		if err != nil || peeked == nil || peeked.ID != qm.ID {
			t.Fatalf("iter %d peek = (%+v, %v), want %s", iter, peeked, err, qm.ID)
		}

		// Consumer B wins the claim first (item is now delivered).
		claimed, claimedOp, ok, err := h.srv.claimQueuedMessageWithOperator(qm.ID)
		if err != nil || !ok || claimedOp != bobOpID {
			t.Fatalf("iter %d consumer B claim = (%+v, %q, %v, %v)", iter, claimed, claimedOp, ok, err)
		}

		// Now race Loop Worker A's stale startLoopTurn (will lose claim -> !found)
		// against Consumer B restoring the item + operator identity under queueOpMu.
		ready := make(chan struct{}, 2)
		start := make(chan struct{})
		var (
			loopErr error
			wg      sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			// Even if restore runs right before/after startLoopTurn hits !found,
			// hold gitBusy only if needed — here we want !found or failed launch,
			// either way bobOpID must survive!
			_, loopErr = h.srv.startLoopTurn(context.Background(), tid, text, peeks)
		}()
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			restored, rok, rerr := h.srv.restoreQueuedMessageWithOperator(tid, claimed.ID, automationOrigin{}, bobOpID)
			if rerr != nil || !rok || restored.ID != claimed.ID {
				t.Errorf("iter %d restore = (%+v, %v, %v), want ok", iter, restored, rok, rerr)
			}
		}()
		<-ready
		<-ready
		close(start)
		wg.Wait()

		if loopErr == nil {
			t.Fatalf("iter %d: expected startLoopTurn to fail (either lost claim or launch failure)", iter)
		}

		// Now pop the restored pending item: bob's operator identity MUST still be intact!
		popped, poppedOp, pok, perr := h.srv.popNextQueuedMessageWithOperator(tid)
		if perr != nil || !pok || popped.ID != qm.ID {
			t.Fatalf("iter %d final pop = (%+v, %q, %v, %v), want %s", iter, popped, poppedOp, pok, perr, qm.ID)
		}
		if poppedOp != bobOpID {
			t.Fatalf("iter %d: losing loop claim wiped restored operator identity: got %q, want %q", iter, poppedOp, bobOpID)
		}
	}
}
