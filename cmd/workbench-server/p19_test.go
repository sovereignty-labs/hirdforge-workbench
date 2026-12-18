package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentpolicy "github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

func TestP19CrossThreadSearchRESTAndTool(t *testing.T) {
	h := newTestServerWith(t, nil)
	repoA := newCommittedRepo(t)
	repoB := newCommittedRepo(t)
	projA := h.openProject(repoA, nil)
	projB := h.openProject(repoB, nil)

	thA := h.createThread(str(projA, "id"), map[string]any{"title": "Keychain Rotation Plan"})
	thB := h.createThread(str(projB, "id"), map[string]any{"title": "Dashboard Polish"})
	tidA, tidB := str(thA, "id"), str(thB, "id")

	uA, _ := h.srv.store.CreateTurn(storepkg.Turn{ThreadID: tidA, Model: "qwen", AccessMode: "standard", State: "finished"})
	_, _ = h.srv.store.CreateMessage(storepkg.Message{ThreadID: tidA, TurnID: uA.ID, Role: "user", Text: "Verify Landlock TCP loopback filter for MCP"})
	uB, _ := h.srv.store.CreateTurn(storepkg.Turn{ThreadID: tidB, Model: "qwen", AccessMode: "standard", State: "finished"})
	_, _ = h.srv.store.CreateMessage(storepkg.Message{ThreadID: tidB, TurnID: uB.ID, Role: "assistant", Text: "Verified Landlock loopback filter on dashboard"})

	// REST search across all projects
	code, resp := h.reqJSON(http.MethodGet, "/api/v1/threads/search?q=Landlock+loopback", nil)
	if code != http.StatusOK {
		t.Fatalf("search status = %d, body = %v", code, resp)
	}
	results, _ := resp["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("all-project search len = %d, want 2: %+v", len(results), results)
	}

	// Project-scoped REST search
	code, resp = h.reqJSON(http.MethodGet, "/api/v1/threads/search?q=Landlock&project_id="+str(projA, "id"), nil)
	if code != http.StatusOK {
		t.Fatalf("project search status = %d", code)
	}
	results, _ = resp["results"].([]any)
	if len(results) != 1 || str(results[0].(map[string]any), "thread_id") != tidA {
		t.Fatalf("project search results = %+v, want only %s", results, tidA)
	}

	// Agent tool defaults to caller's project, '*' searches all projects.
	tool := &threadSearchTool{server: h.srv, threadID: tidA}
	r1 := tool.Execute(map[string]any{"query": "Landlock"})
	if r1.Error != "" || !strings.Contains(r1.Output, tidA) || strings.Contains(r1.Output, tidB) {
		t.Fatalf("default thread_search = %+v", r1)
	}
	r2 := tool.Execute(map[string]any{"query": "Landlock", "projectId": "*"})
	if r2.Error != "" || !strings.Contains(r2.Output, tidA) || !strings.Contains(r2.Output, tidB) {
		t.Fatalf("wildcard thread_search = %+v", r2)
	}
}

func TestP19ThreadForkAndMergeBackRESTAndTools(t *testing.T) {
	stub := newStubModel(t, 0,
		scriptedReply{content: "parent reply 1"},
		scriptedReply{content: "parent reply 2"},
		scriptedReply{content: "received merge back cleanly"},
	)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "Main Feature Thread"})
	parentID := str(th, "id")

	// Run 2 turns on parent thread.
	_, s1 := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/messages", map[string]any{"text": "turn 1 prompt"})
	waitTerminal(t, h, str(s1, "id"))
	_, s2 := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/messages", map[string]any{"text": "turn 2 prompt"})
	waitTerminal(t, h, str(s2, "id"))

	parentMsgs := h.srv.store.ListMessages(parentID)
	if len(parentMsgs) != 4 {
		t.Fatalf("parent messages = %d, want 4", len(parentMsgs))
	}
	cutoffMsgID := parentMsgs[1].ID // end of turn 1

	// Fork up to turn 1 via REST.
	code, forkResp := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/fork", map[string]any{
		"title":            "Spike: Alt Approach",
		"up_to_message_id": cutoffMsgID,
	})
	if code != http.StatusCreated {
		t.Fatalf("fork status = %d, body = %v", code, forkResp)
	}
	if int(forkResp["copied_messages"].(float64)) != 2 {
		t.Fatalf("copied_messages = %v, want 2", forkResp["copied_messages"])
	}
	forkTh := obj(forkResp, "thread")
	forkID := str(forkTh, "id")
	if str(forkTh, "forked_from_thread_id") != parentID || str(forkTh, "forked_at_message_id") != cutoffMsgID {
		t.Fatalf("fork lineage = %+v", forkTh)
	}
	forkMsgs := h.srv.store.ListMessages(forkID)
	if len(forkMsgs) != 2 || forkMsgs[0].Text != "turn 1 prompt" || forkMsgs[1].Text != "parent reply 1" {
		t.Fatalf("forked messages = %+v", forkMsgs)
	}

	// Make a commit in the fork worktree so merge-back captures git diff --stat!
	forkWT := str(forkTh, "worktree_path")
	if err := os.WriteFile(filepath.Join(forkWT, "spike.txt"), []byte("experiment result\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCapture(context.Background(), forkWT, "add", "spike.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCapture(context.Background(), forkWT, "-c", "user.email=test@example.com", "-c", "user.name=Test", "commit", "-m", "spike experiment"); err != nil {
		t.Fatal(err)
	}

	// Privilege ceiling: a managed caller cannot fork with unmanaged access_mode!
	_, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+forkID, map[string]any{"access_mode": "managed"})
	forkTool := &threadForkTool{server: h.srv, threadID: forkID, ctx: context.Background()}
	privRes := forkTool.Execute(map[string]any{"accessMode": "unmanaged"})
	if privRes.Error == "" || !strings.Contains(privRes.Error, "broader") {
		t.Fatalf("expected privilege ceiling refusal, got %+v", privRes)
	}

	// Restore fork access_mode to standard and merge back into parent (archiving source fork).
	_, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+forkID, map[string]any{"access_mode": "standard"})
	code, mergeResp := h.reqJSON(http.MethodPost, "/api/v1/threads/"+forkID+"/merge-back", map[string]any{
		"summary":        "Spike confirmed approach A is 3x faster.",
		"archive_source": true,
	})
	if code != http.StatusOK {
		t.Fatalf("merge-back status = %d, body = %v", code, mergeResp)
	}
	if str(mergeResp, "target_thread_id") != parentID || mergeResp["archived_source"] != true {
		t.Fatalf("merge-back resp = %+v", mergeResp)
	}

	// Wait for parent turn triggered by merge-back to finish and verify provenance + diff stat landed.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		msgs := h.srv.store.ListMessages(parentID)
		if len(msgs) >= 6 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	parentMsgs = h.srv.store.ListMessages(parentID)
	foundMerge := false
	for _, m := range parentMsgs {
		if m.Role == "user" && strings.Contains(m.Text, "Merged back from fork") && strings.Contains(m.Text, "spike.txt") {
			foundMerge = true
			break
		}
	}
	if !foundMerge {
		t.Fatalf("parent transcript missing merge-back provenance/diff: %+v", parentMsgs)
	}
	updatedFork, _ := h.srv.store.GetThread(forkID)
	if updatedFork.MergedIntoThreadID == nil || *updatedFork.MergedIntoThreadID != parentID || updatedFork.ArchivedAt == nil {
		t.Fatalf("fork thread after merge-back = %+v", updatedFork)
	}
}

func TestP19DurableEditableQueueLifecycle(t *testing.T) {
	stub := newStubModel(t, 1,
		scriptedReply{content: "turn 1 partial"},
		scriptedReply{content: "turn 1 after promoted steer"},
		scriptedReply{content: "turn 2 reply"},
	)
	defer stub.unblock()
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "Editable Queue"})
	tid := str(th, "id")

	// Start turn 1 (blocked on inference call 1).
	_, ses1 := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "initial task"})
	sid1 := str(ses1, "id")
	waitRunning(t, h, tid)
	waitStubBody(t, stub, 1)

	// Queue 3 follow-up items while turn 1 is running (mode: "queue").
	code, r1 := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "item A", "mode": "queue"})
	if code != http.StatusAccepted || r1["queued"] != true {
		t.Fatalf("queue A = %d %v", code, r1)
	}
	qA := str(obj(r1, "queue_item"), "id")

	code, r2 := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "item B", "mode": "queue"})
	if code != http.StatusAccepted {
		t.Fatalf("queue B = %d %v", code, r2)
	}
	qB := str(obj(r2, "queue_item"), "id")

	code, r3 := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/queue", map[string]any{"text": "item C", "mode": "queue"})
	if code != http.StatusCreated {
		t.Fatalf("queue C = %d %v", code, r3)
	}
	qC := str(r3, "id")

	// Edit item B, cancel item C, reorder [B, A], promote B to steer!
	code, edited := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid+"/queue/"+qB, map[string]any{"text": "PROMOTED-STEER-B"})
	if code != http.StatusOK || str(edited, "text") != "PROMOTED-STEER-B" {
		t.Fatalf("edit B = %d %v", code, edited)
	}
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/threads/"+tid+"/queue/"+qC, nil)
	if code != http.StatusOK {
		t.Fatalf("cancel C = %d", code)
	}
	code, reord := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/queue/reorder", map[string]any{"item_ids": []string{qB, qA}})
	if code != http.StatusOK {
		t.Fatalf("reorder = %d %v", code, reord)
	}
	code, prom := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/queue/"+qB+"/promote", nil)
	if code != http.StatusOK || str(prom, "mode") != storepkg.QueueModeSteer {
		t.Fatalf("promote B = %d %v", code, prom)
	}

	// Unblock stub -> turn 1 should consume promoted steer B mid-turn, then after
	// turn 1 finishes, queued item A should automatically launch turn 2!
	stub.unblock()
	waitTerminal(t, h, sid1)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		msgs := h.srv.store.ListMessages(tid)
		if len(msgs) >= 5 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	msgs := h.srv.store.ListMessages(tid)
	var texts []string
	for _, m := range msgs {
		texts = append(texts, m.Text)
	}
	joined := strings.Join(texts, "|")
	if !strings.Contains(joined, "PROMOTED-STEER-B") || !strings.Contains(joined, "item A") || strings.Contains(joined, "item C") {
		t.Fatalf("unexpected transcript after queue edit/cancel/promote/drain: %v", texts)
	}
	if n := h.srv.store.CountPendingQueuedMessages(tid); n != 0 {
		t.Fatalf("remaining pending queued messages = %d, want 0", n)
	}
}

func TestP19MergeBackForeignSourcePolicyAndArchiveQueueCancel(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "received merged summary"})
	h := newTestServerWith(t, func(c *Config) { c.InferenceURL = stub.base(); c.InferenceAPIKey = "test-key" })
	repoA := newCommittedRepo(t)
	repoB := newCommittedRepo(t)
	projA := h.openProject(repoA, nil)
	projB := h.openProject(repoB, nil)

	thA1 := h.createThread(str(projA, "id"), map[string]any{"title": "Target A"})
	thB := h.createThread(str(projB, "id"), map[string]any{"title": "Foreign Source B"})
	tidA1, tidB := str(thA1, "id"), str(thB, "id")

	// Policy: classifyEffect must hold thread_merge_back when sourceThreadId is in another project!
	pol := newTieredPolicy(h.srv.decisions, tidA1, "s_p19", modeStandard, str(thA1, "worktree_path"), nil, nil, nil)
	pol.sameProject = func(otherID string) bool {
		other, ok := h.srv.store.GetThread(otherID)
		return ok && other.ProjectID == str(projA, "id")
	}
	tier, rule, _ := pol.classifyEffect(agentpolicy.Effect{
		Kind: agentpolicy.EffectTool,
		Tool: threadMergeBackToolName,
		Args: map[string]any{
			"sourceThreadId": tidB,
			"targetThreadId": tidA1,
			"summary":        "foreign summary",
		},
	})
	if tier != tierHeld || rule != "interop.cross_project" {
		t.Fatalf("foreign-source merge-back classified (%s, %s), want (held, interop.cross_project)", tier, rule)
	}

	// Merge-back with archive_source:true cancels pending queued messages on source thread.
	srcFork := h.createThread(str(projA, "id"), map[string]any{"title": "Source Fork"})
	srcID := str(srcFork, "id")
	if _, err := h.srv.store.EnqueueMessage(srcID, "stale queued item", storepkg.QueueModeQueue); err != nil {
		t.Fatalf("EnqueueMessage: %v", err)
	}
	code, resp := h.reqJSON(http.MethodPost, "/api/v1/threads/"+srcID+"/merge-back", map[string]any{
		"target_thread_id": tidA1,
		"summary":          "Done with spike",
		"archive_source":   true,
		"mode":             "queue",
	})
	if code != http.StatusOK {
		t.Fatalf("merge-back status = %d body=%v", code, resp)
	}
	if pending := h.srv.store.CountPendingQueuedMessages(srcID); pending != 0 {
		t.Fatalf("pending queued messages on archived source = %d, want 0", pending)
	}
}

func TestP19SteerAndPromoteNotifyLiveHost(t *testing.T) {
	stub := newStubModel(t, 1,
		scriptedReply{content: "turn 1 done"},
		scriptedReply{content: "turn 1 after steer"},
	)
	defer stub.unblock()
	h := newTestServerWith(t, func(c *Config) { c.InferenceURL = stub.base(); c.InferenceAPIKey = "test-key" })
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "notify-thread"})
	tid := str(th, "id")

	code, m1 := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "start"})
	if code != http.StatusAccepted {
		t.Fatalf("start = %d %v", code, m1)
	}
	sid1 := str(m1, "id")
	waitRunning(t, h, tid)
	waitStubBody(t, stub, 1)

	host := h.srv.liveHost(tid)
	if host == nil || host.steerNotify() == nil {
		t.Fatalf("expected live host with non-nil steerNotify")
	}

	// Queue-next item must NOT wake steerNotify.
	code, rQ := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "wait for next", "mode": "queue"})
	if code != http.StatusAccepted {
		t.Fatalf("queue = %d %v", code, rQ)
	}
	qID := str(obj(rQ, "queue_item"), "id")
	select {
	case <-host.steerNotify():
		t.Fatalf("mode=queue must not fire steerNotify")
	default:
	}

	// Promoting that item to steer MUST wake steerNotify.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/queue/"+qID+"/promote", nil)
	if code != http.StatusOK {
		t.Fatalf("promote = %d", code)
	}
	select {
	case <-host.steerNotify():
	case <-time.After(time.Second):
		t.Fatalf("promote to steer did not fire steerNotify")
	}

	// Direct mode=steer MUST also wake steerNotify.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "urgent steer", "mode": "steer"})
	if code != http.StatusAccepted {
		t.Fatalf("steer = %d", code)
	}
	select {
	case <-host.steerNotify():
	case <-time.After(time.Second):
		t.Fatalf("mode=steer did not fire steerNotify")
	}

	stub.unblock()
	waitTerminal(t, h, sid1)
}
