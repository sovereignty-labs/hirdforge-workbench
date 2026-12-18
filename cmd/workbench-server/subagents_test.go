package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

type subagentTestHarness struct {
	t   *testing.T
	srv *Server
}

func newSubagentTestHarness(t *testing.T) *subagentTestHarness {
	t.Helper()
	cfg := Config{
		DataDir:      t.TempDir(),
		Models:       []string{"qwen", "swarm1", "dense2"},
		DefaultModel: "qwen",
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return &subagentTestHarness{t: t, srv: srv}
}

func (h *subagentTestHarness) reqJSON(method, path string, body any) (int, map[string]any) {
	h.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			h.t.Fatalf("encode %s %s: %v", method, path, err)
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	h.srv.Handler().ServeHTTP(w, req)
	var out map[string]any
	if len(w.Body.Bytes()) > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &out)
	}
	return w.Code, out
}

func (h *subagentTestHarness) reqJSONArray(method, path string) (int, []map[string]any) {
	h.t.Helper()
	w := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(w, httptest.NewRequest(method, path, nil))
	var out []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		h.t.Fatalf("decode array %s %s (%d): %v (%s)", method, path, w.Code, err, w.Body.String())
	}
	return w.Code, out
}

func (h *subagentTestHarness) openProject(path string) map[string]any {
	h.t.Helper()
	code, out := h.reqJSON(http.MethodPost, "/api/v1/projects", map[string]any{"path": path})
	if code != http.StatusCreated {
		h.t.Fatalf("POST /api/v1/projects: %d %+v", code, out)
	}
	return out
}

func (h *subagentTestHarness) createThread(projectID string, body map[string]any) map[string]any {
	h.t.Helper()
	code, out := h.reqJSON(http.MethodPost, "/api/v1/projects/"+projectID+"/threads", body)
	if code != http.StatusCreated {
		h.t.Fatalf("POST threads: %d %+v", code, out)
	}
	return out
}

func findThreadJSON(list []map[string]any, id string) map[string]any {
	for _, m := range list {
		if str(m, "id") == id {
			return m
		}
	}
	return nil
}

func TestSubagentTaskChildLifecycleAndFiltering(t *testing.T) {
	h := newSubagentTestHarness(t)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo)
	pid := str(proj, "id")

	parent := h.createThread(pid, map[string]any{"title": "Main Orchestrator"})
	parentID := str(parent, "id")

	// Create a task(...) child thread linked via parent_thread_id.
	childTh, err := h.srv.createChildThreadWithOptions(context.Background(), pid, parentID, "Queued Worker", childThreadOptions{
		Model: "swarm1",
	})
	if err != nil {
		t.Fatalf("createChildThreadWithOptions: %v", err)
	}
	ct, err := h.srv.store.CreateChildTask(storepkg.ChildTask{
		ParentThreadID:  parentID,
		ParentSessionID: "s_parent_1",
		ProjectID:       pid,
		ChildThreadID:   childTh.ID,
		Prompt:          "do work",
		State:           storepkg.ChildTaskQueued,
		WorktreePath:    childTh.WorktreePath,
		Branch:          childTh.Branch,
		SquadRole:       "local-swarm1",
		Model:           "swarm1",
		HarnessID:       "native",
	})
	if err != nil {
		t.Fatalf("CreateChildTask: %v", err)
	}

	// 1. Queued child is marked is_subagent + auto_hide_on_complete + subagent_status="queued",
	// and appears in both default list and ?include_active_subagents=true.
	code, activeList := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads: %d", code)
	}
	queuedRow := findThreadJSON(activeList, childTh.ID)
	if queuedRow == nil {
		t.Fatalf("expected queued task child %s in active list", childTh.ID)
	}
	if queuedRow["is_subagent"] != true || queuedRow["auto_hide_on_complete"] != true {
		t.Fatalf("expected is_subagent & auto_hide_on_complete true, got %+v", queuedRow)
	}
	if str(queuedRow, "subagent_status") != subagentStatusQueued {
		t.Fatalf("subagent_status = %q, want %q", str(queuedRow, "subagent_status"), subagentStatusQueued)
	}
	if str(queuedRow, "parent_thread_id") != parentID {
		t.Fatalf("parent_thread_id = %q, want %q", str(queuedRow, "parent_thread_id"), parentID)
	}
	if str(queuedRow, "squad_role") != "local-swarm1" {
		t.Fatalf("squad_role = %q, want local-swarm1", str(queuedRow, "squad_role"))
	}

	// 2. Transition queued -> running: stays visible with subagent_status="running".
	if _, err := h.srv.store.TransitionChildTask(ct.ID, storepkg.ChildTaskQueued, storepkg.ChildTaskRunning, storepkg.ChildTaskTransition{
		Model: strPtrOf("swarm1"),
	}); err != nil {
		t.Fatalf("TransitionChildTask running: %v", err)
	}
	code, activeList = h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads running: %d", code)
	}
	runRow := findThreadJSON(activeList, childTh.ID)
	if runRow == nil || str(runRow, "subagent_status") != subagentStatusRunning {
		t.Fatalf("expected running child in active list, got %+v", runRow)
	}

	// ?include_subagents=false excludes subagents completely.
	code, topOnly := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads?include_subagents=false")
	if code != http.StatusOK {
		t.Fatalf("GET top-only threads: %d", code)
	}
	if findThreadJSON(topOnly, childTh.ID) != nil {
		t.Fatalf("include_subagents=false must hide subagent %s", childTh.ID)
	}
	if findThreadJSON(topOnly, parentID) == nil {
		t.Fatalf("include_subagents=false must keep parent %s", parentID)
	}

	// 3. Clean completion (running -> done): disappears from ?include_active_subagents=true,
	// remains intact in default list with subagent_status="done".
	if _, err := h.srv.store.TransitionChildTask(ct.ID, storepkg.ChildTaskRunning, storepkg.ChildTaskDone, storepkg.ChildTaskTransition{
		Result: strPtrOf("all good"),
	}); err != nil {
		t.Fatalf("TransitionChildTask done: %v", err)
	}
	code, activeList = h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads after done: %d", code)
	}
	if findThreadJSON(activeList, childTh.ID) != nil {
		t.Fatalf("cleanly finished child %s must auto-hide from active list", childTh.ID)
	}
	code, fullList := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads")
	if code != http.StatusOK {
		t.Fatalf("GET full threads: %d", code)
	}
	doneRow := findThreadJSON(fullList, childTh.ID)
	if doneRow == nil || str(doneRow, "subagent_status") != subagentStatusDone {
		t.Fatalf("expected completed child in full list with status=done, got %+v", doneRow)
	}
	if doneRow["archived_at"] != nil {
		t.Fatalf("non-destructive hide must keep archived_at nil, got %v", doneRow["archived_at"])
	}

	// 4. Failed child task stays visible in ?include_active_subagents=true.
	failedChild, err := h.srv.createChildThreadWithOptions(context.Background(), pid, parentID, "Failed Worker", childThreadOptions{})
	if err != nil {
		t.Fatalf("createChildThreadWithOptions failed: %v", err)
	}
	ctFail, err := h.srv.store.CreateChildTask(storepkg.ChildTask{
		ParentThreadID:  parentID,
		ParentSessionID: "s_parent_1",
		ProjectID:       pid,
		ChildThreadID:   failedChild.ID,
		Prompt:          "explode",
		State:           storepkg.ChildTaskQueued,
		WorktreePath:    failedChild.WorktreePath,
		Branch:          failedChild.Branch,
		HarnessID:       "native",
	})
	if err != nil {
		t.Fatalf("CreateChildTask failed: %v", err)
	}
	if _, err := h.srv.store.TransitionChildTask(ctFail.ID, storepkg.ChildTaskQueued, storepkg.ChildTaskFailed, storepkg.ChildTaskTransition{
		Result: strPtrOf("boom"),
	}); err != nil {
		t.Fatalf("TransitionChildTask failed: %v", err)
	}
	code, activeList = h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads with failed child: %d", code)
	}
	failRow := findThreadJSON(activeList, failedChild.ID)
	if failRow == nil || str(failRow, "subagent_status") != subagentStatusFailed {
		t.Fatalf("failed subagent must stay visible in active list, got %+v", failRow)
	}

	// 5. Follow-up errored session on a previously-done task child must surface as failed
	// rather than being masked by the older ChildTaskDone record.
	followErr := "follow-up provider error"
	if _, err := h.srv.store.CreateSession(storepkg.Session{
		ThreadID: childTh.ID,
		Status:   "error",
		Task:     "follow-up",
		Model:    "swarm1",
		Mode:     modeStandard,
		Error:    &followErr,
	}); err != nil {
		t.Fatalf("CreateSession follow-up error: %v", err)
	}
	code, activeList = h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads after follow-up error: %d", code)
	}
	if row := findThreadJSON(activeList, childTh.ID); row == nil || str(row, "subagent_status") != subagentStatusFailed {
		t.Fatalf("errored follow-up on done task child must surface as failed, got %+v", row)
	}
}

func TestSubagentThreadLaunchNestedAndCrossProject(t *testing.T) {
	h := newSubagentTestHarness(t)
	metaRepo := newCommittedRepo(t)
	wbRepo := newCommittedRepo(t)
	metaProj := h.openProject(metaRepo)
	wbProj := h.openProject(wbRepo)
	metaPID := str(metaProj, "id")
	wbPID := str(wbProj, "id")

	metaThread := h.createThread(metaPID, map[string]any{"title": "Meta Coordinator"})
	metaID := str(metaThread, "id")

	// Cross-project launch: meta -> workbench QB thread.
	qbRes, err := h.srv.launchTopLevelThread(context.Background(), metaID, launchThreadInput{
		Title:         "Workbench QB",
		ProjectID:     wbPID,
		ModelOverride: "swarm1",
	})
	if err != nil {
		t.Fatalf("launchTopLevelThread cross-project QB: %v", err)
	}
	qbID := qbRes.Thread.ID

	// Nested launch: workbench QB -> workbench worker thread.
	workerRes, err := h.srv.launchTopLevelThread(context.Background(), qbID, launchThreadInput{
		Title:         "Wave 1 Worker",
		ProjectID:     wbPID,
		ModelOverride: "dense2",
	})
	if err != nil {
		t.Fatalf("launchTopLevelThread nested worker: %v", err)
	}
	workerID := workerRes.Thread.ID

	// Verify linkage on both threads.
	if qbRes.Thread.LaunchedByThreadID == nil || *qbRes.Thread.LaunchedByThreadID != metaID {
		t.Fatalf("QB launched_by_thread_id = %v, want %s", qbRes.Thread.LaunchedByThreadID, metaID)
	}
	if !qbRes.Thread.IsSubagent || !qbRes.Thread.AutoHideOnComplete {
		t.Fatalf("expected QB is_subagent & auto_hide_on_complete true")
	}
	if workerRes.Thread.LaunchedByThreadID == nil || *workerRes.Thread.LaunchedByThreadID != qbID {
		t.Fatalf("worker launched_by_thread_id = %v, want %s", workerRes.Thread.LaunchedByThreadID, qbID)
	}

	// Simulate active session on worker -> running & visible.
	ses, err := h.srv.store.CreateSession(storepkg.Session{
		ThreadID: workerID,
		Status:   "running",
		Task:     "build feature",
		Model:    "dense2",
		Mode:     modeStandard,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := h.srv.store.SetThreadSession(workerID, storepkg.SessionSummary{
		ID:        ses.ID,
		Status:    "running",
		StartedAt: ses.StartedAt,
		Model:     "dense2",
	}); err != nil {
		t.Fatalf("SetThreadSession: %v", err)
	}

	code, activeList := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+wbPID+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads: %d", code)
	}
	wRow := findThreadJSON(activeList, workerID)
	if wRow == nil || str(wRow, "subagent_status") != subagentStatusRunning {
		t.Fatalf("expected running launched worker in active list, got %+v", wRow)
	}
	if str(wRow, "launched_by_thread_id") != qbID {
		t.Fatalf("launched_by_thread_id = %q, want %q", str(wRow, "launched_by_thread_id"), qbID)
	}

	// Clean session completion -> auto-hides from active list.
	ses.Status = "finished"
	if err := h.srv.store.UpdateSession(ses); err != nil {
		t.Fatalf("UpdateSession finished: %v", err)
	}
	if err := h.srv.store.ClearThreadSessionIf(workerID, ses.ID); err != nil {
		t.Fatalf("ClearThreadSessionIf: %v", err)
	}
	code, activeList = h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+wbPID+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads after finish: %d", code)
	}
	if findThreadJSON(activeList, workerID) != nil {
		t.Fatalf("cleanly finished launched worker %s must auto-hide", workerID)
	}

	// Error session -> status="failed", stays visible in active list!
	errMsg := "provider 502"
	ses.Status = "error"
	ses.Error = &errMsg
	if err := h.srv.store.UpdateSession(ses); err != nil {
		t.Fatalf("UpdateSession error: %v", err)
	}
	code, activeList = h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+wbPID+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads after error: %d", code)
	}
	wErrRow := findThreadJSON(activeList, workerID)
	if wErrRow == nil || str(wErrRow, "subagent_status") != subagentStatusFailed {
		t.Fatalf("errored launched worker must remain visible with status=failed, got %+v", wErrRow)
	}

	// Operator-stopped session -> status="cancelled", hides cleanly.
	opStopMsg := "session stopped by operator"
	ses.Error = &opStopMsg
	if err := h.srv.store.UpdateSession(ses); err != nil {
		t.Fatalf("UpdateSession operator stop: %v", err)
	}
	code, activeList = h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+wbPID+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads after operator stop: %d", code)
	}
	if findThreadJSON(activeList, workerID) != nil {
		t.Fatalf("operator-stopped worker %s should not be treated as unexpected failure", workerID)
	}
}

func TestSubagentRetentionSafetyRules(t *testing.T) {
	h := newSubagentTestHarness(t)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo)
	pid := str(proj, "id")

	parent := h.createThread(pid, map[string]any{"title": "Main"})
	parentID := str(parent, "id")

	// 1. Subagent with a pending approval hold stays visible with subagent_status="held".
	heldWorkerRes, err := h.srv.launchTopLevelThread(context.Background(), parentID, launchThreadInput{
		Title:     "Held Worker",
		ProjectID: pid,
	})
	if err != nil {
		t.Fatalf("launch held worker: %v", err)
	}
	heldID := heldWorkerRes.Thread.ID
	rec, _, err := h.srv.decisions.register(
		heldID, "s_held_1", modeStandard, "host_exec",
		map[string]interface{}{"command": "echo hi"},
		"held", "host_exec", "requires operator approval",
	)
	if err != nil {
		t.Fatalf("register decision: %v", err)
	}

	// 2. Subagent with a pending user question stays visible with subagent_status="waiting".
	qWorkerRes, err := h.srv.launchTopLevelThread(context.Background(), parentID, launchThreadInput{
		Title:     "Question Worker",
		ProjectID: pid,
	})
	if err != nil {
		t.Fatalf("launch question worker: %v", err)
	}
	qID := qWorkerRes.Thread.ID
	uq, err := h.srv.store.CreateUserQuestion(storepkg.UserQuestion{
		ThreadID:      qID,
		SessionID:     "s_q_1",
		Status:        storepkg.QuestionStatusPending,
		QuestionsJSON: `[{"id":"q1","question":"Proceed with migration?"}]`,
		ExpiresAt:     "2099-01-01T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("CreateUserQuestion: %v", err)
	}

	// 3. Subagent with a pending secret request stays visible with subagent_status="waiting".
	secWorkerRes, err := h.srv.launchTopLevelThread(context.Background(), parentID, launchThreadInput{
		Title:     "Secret Worker",
		ProjectID: pid,
	})
	if err != nil {
		t.Fatalf("launch secret worker: %v", err)
	}
	secID := secWorkerRes.Thread.ID
	if _, _, err := h.srv.store.CreateSecretRequest(storepkg.SecretRequest{
		ThreadID:   secID,
		Label:      "Vault token",
		Reason:     "Rotate key",
		Status:     storepkg.SecretRequestPending,
		ReuseScope: storepkg.SecretReuseOnce,
	}); err != nil {
		t.Fatalf("CreateSecretRequest: %v", err)
	}

	code, activeList := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads: %d", code)
	}
	if row := findThreadJSON(activeList, heldID); row == nil || str(row, "subagent_status") != subagentStatusHeld {
		t.Fatalf("held worker must be visible with status=held, got %+v", row)
	}
	if row := findThreadJSON(activeList, qID); row == nil || str(row, "subagent_status") != subagentStatusWaiting {
		t.Fatalf("question worker must be visible with status=waiting, got %+v", row)
	}
	if row := findThreadJSON(activeList, secID); row == nil || str(row, "subagent_status") != subagentStatusWaiting {
		t.Fatalf("secret worker must be visible with status=waiting, got %+v", row)
	}

	// Resolve the hold and question: both become idle/clean and drop out of active list.
	if _, err := h.srv.decisions.decide(heldID, rec.ID, decisionApprove, "ok", nil); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if _, err := h.srv.store.ResolveUserQuestionTerminal(uq.ID, storepkg.QuestionStatusAnswered, "", nowRFC3339()); err != nil {
		t.Fatalf("ResolveUserQuestionTerminal: %v", err)
	}

	code, activeList = h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads?include_active_subagents=true")
	if code != http.StatusOK {
		t.Fatalf("GET active threads after resolve: %d", code)
	}
	if findThreadJSON(activeList, heldID) != nil {
		t.Fatalf("resolved idle held worker %s should no longer appear in active list", heldID)
	}
	if findThreadJSON(activeList, qID) != nil {
		t.Fatalf("resolved idle question worker %s should no longer appear in active list", qID)
	}
	if findThreadJSON(activeList, secID) == nil {
		t.Fatalf("unresolved secret worker %s must still appear in active list", secID)
	}
}

func TestSubagentInteropThreadListCompatibility(t *testing.T) {
	h := newSubagentTestHarness(t)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo)
	pid := str(proj, "id")

	parent := h.createThread(pid, map[string]any{"title": "Parent"})
	parentID := str(parent, "id")

	runChild, err := h.srv.createChildThreadWithOptions(context.Background(), pid, parentID, "Active Child", childThreadOptions{})
	if err != nil {
		t.Fatalf("create active child: %v", err)
	}
	if _, err := h.srv.store.CreateChildTask(storepkg.ChildTask{
		ParentThreadID:  parentID,
		ParentSessionID: "s_p",
		ProjectID:       pid,
		ChildThreadID:   runChild.ID,
		Prompt:          "work",
		State:           storepkg.ChildTaskRunning,
		WorktreePath:    runChild.WorktreePath,
		Branch:          runChild.Branch,
		HarnessID:       "native",
	}); err != nil {
		t.Fatalf("CreateChildTask running: %v", err)
	}

	doneChild, err := h.srv.createChildThreadWithOptions(context.Background(), pid, parentID, "Done Child", childThreadOptions{})
	if err != nil {
		t.Fatalf("create done child: %v", err)
	}
	if _, err := h.srv.store.CreateChildTask(storepkg.ChildTask{
		ParentThreadID:  parentID,
		ParentSessionID: "s_p",
		ProjectID:       pid,
		ChildThreadID:   doneChild.ID,
		Prompt:          "done",
		State:           storepkg.ChildTaskDone,
		WorktreePath:    doneChild.WorktreePath,
		Branch:          doneChild.Branch,
		HarnessID:       "native",
	}); err != nil {
		t.Fatalf("CreateChildTask done: %v", err)
	}

	tool := &threadListTool{server: h.srv, threadID: parentID}
	parseIDs := func(args map[string]any) map[string]map[string]any {
		t.Helper()
		res := tool.Execute(args)
		if res.Error != "" {
			t.Fatalf("thread_list(%v) error: %s", args, res.Error)
		}
		var out struct {
			Threads []map[string]any `json:"threads"`
		}
		if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		byID := map[string]map[string]any{}
		for _, item := range out.Threads {
			byID[str(item, "id")] = item
		}
		return byID
	}

	// Default includeSubagents=false preserves backwards compatibility (hides task children).
	def := parseIDs(map[string]any{})
	if _, ok := def[parentID]; !ok {
		t.Fatalf("default thread_list missing parent %s", parentID)
	}
	if _, ok := def[runChild.ID]; ok {
		t.Fatalf("default thread_list must keep hiding task child %s when includeSubagents=false", runChild.ID)
	}
	if _, ok := def[doneChild.ID]; ok {
		t.Fatalf("default thread_list must hide done task child %s", doneChild.ID)
	}

	// includeActiveSubagents=true surfaces active task child and hides done task child.
	act := parseIDs(map[string]any{"includeActiveSubagents": true})
	if row, ok := act[runChild.ID]; !ok {
		t.Fatalf("includeActiveSubagents=true must include running task child %s", runChild.ID)
	} else if str(row, "subagentStatus") != subagentStatusRunning || row["isSubagent"] != true {
		t.Fatalf("unexpected active child metadata: %+v", row)
	}
	if _, ok := act[doneChild.ID]; ok {
		t.Fatalf("includeActiveSubagents=true must hide done task child %s", doneChild.ID)
	}

	// includeSubagents=true returns all children.
	all := parseIDs(map[string]any{"includeSubagents": true})
	if _, ok := all[runChild.ID]; !ok {
		t.Fatalf("includeSubagents=true missing running child")
	}
	if _, ok := all[doneChild.ID]; !ok {
		t.Fatalf("includeSubagents=true missing done child")
	}
}

// launchErroredWorker launches a thread_launch worker whose only session
// ended in error with the given message, finished at finishedAt.
func (h *subagentTestHarness) launchErroredWorker(t *testing.T, parentID, projectID, title, errMsg string, finishedAt time.Time) string {
	t.Helper()
	res, err := h.srv.launchTopLevelThread(context.Background(), parentID, launchThreadInput{
		Title:     title,
		ProjectID: projectID,
	})
	if err != nil {
		t.Fatalf("launch %s: %v", title, err)
	}
	fin := finishedAt.UTC().Format(time.RFC3339)
	if _, err := h.srv.store.CreateSession(storepkg.Session{
		ThreadID:   res.Thread.ID,
		Status:     "error",
		Task:       "work",
		Model:      "qwen",
		Mode:       modeStandard,
		Error:      &errMsg,
		FinishedAt: &fin,
	}); err != nil {
		t.Fatalf("CreateSession %s: %v", title, err)
	}
	return res.Thread.ID
}

func TestSubagentServerShutdownIsCancelledNotFailed(t *testing.T) {
	h := newSubagentTestHarness(t)
	proj := h.openProject(newCommittedRepo(t))
	pid := str(proj, "id")
	parentID := str(h.createThread(pid, map[string]any{"title": "Main"}), "id")

	now := time.Now()
	shutdownID := h.launchErroredWorker(t, parentID, pid, "Shutdown", "stopped by server shutdown: context canceled", now)
	restartID := h.launchErroredWorker(t, parentID, pid, "Restart", "session interrupted by server restart", now)
	freshID := h.launchErroredWorker(t, parentID, pid, "Fresh", "provider 502", now.Add(-5*time.Minute))
	staleID := h.launchErroredWorker(t, parentID, pid, "Stale", "provider 502", now.Add(-2*time.Hour))

	_, active := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads?include_active_subagents=1")
	_, full := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads")

	for _, id := range []string{shutdownID, restartID} {
		row := findThreadJSON(full, id)
		if row == nil || str(row, "subagent_status") != subagentStatusCancelled {
			t.Fatalf("%s: restart/shutdown interruption must be cancelled, got %+v", id, row)
		}
		if findThreadJSON(active, id) != nil {
			t.Fatalf("%s: interrupted subagent must auto-hide from the active list", id)
		}
	}

	fresh := findThreadJSON(active, freshID)
	if fresh == nil || str(fresh, "subagent_status") != subagentStatusFailed {
		t.Fatalf("fresh failure must surface as failed, got %+v", fresh)
	}
	if str(fresh, "last_session_finished_at") == "" {
		t.Fatalf("failed subagent must carry last_session_finished_at, got %+v", fresh)
	}

	// Stale failure: still failed in the full list (history), hidden from the
	// active listing.
	stale := findThreadJSON(full, staleID)
	if stale == nil || str(stale, "subagent_status") != subagentStatusFailed {
		t.Fatalf("stale failure stays failed in the full list, got %+v", stale)
	}
	if findThreadJSON(active, staleID) != nil {
		t.Fatalf("failure older than %s must age out of include_active_subagents", subagentFailureAttentionWindow)
	}
}

func TestSubagentChildTaskFailedBySessionShutdownIsCancelled(t *testing.T) {
	h := newSubagentTestHarness(t)
	proj := h.openProject(newCommittedRepo(t))
	pid := str(proj, "id")
	parentID := str(h.createThread(pid, map[string]any{"title": "Main"}), "id")

	child, err := h.srv.createChildThreadWithOptions(context.Background(), pid, parentID, "Interrupted Child", childThreadOptions{})
	if err != nil {
		t.Fatalf("createChildThreadWithOptions: %v", err)
	}
	msg := "stopped by server shutdown: context canceled"
	fin := time.Now().UTC().Format(time.RFC3339)
	ses, err := h.srv.store.CreateSession(storepkg.Session{
		ThreadID: child.ID, Status: "error", Task: "work", Model: "qwen", Mode: modeStandard,
		Error: &msg, FinishedAt: &fin, Child: true,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	ct, err := h.srv.store.CreateChildTask(storepkg.ChildTask{
		ParentThreadID: parentID, ParentSessionID: "s_p", ProjectID: pid,
		ChildThreadID: child.ID, ChildSessionID: ses.ID, Prompt: "work",
		State: storepkg.ChildTaskQueued, WorktreePath: child.WorktreePath,
		Branch: child.Branch, HarnessID: "native",
	})
	if err != nil {
		t.Fatalf("CreateChildTask: %v", err)
	}
	if _, err := h.srv.store.TransitionChildTask(ct.ID, storepkg.ChildTaskQueued, storepkg.ChildTaskFailed, storepkg.ChildTaskTransition{
		Result: strPtrOf("child error: " + msg),
	}); err != nil {
		t.Fatalf("TransitionChildTask: %v", err)
	}

	_, full := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads")
	row := findThreadJSON(full, child.ID)
	if row == nil || str(row, "subagent_status") != subagentStatusCancelled {
		t.Fatalf("child task failed only by shutdown must be cancelled, got %+v", row)
	}
}
