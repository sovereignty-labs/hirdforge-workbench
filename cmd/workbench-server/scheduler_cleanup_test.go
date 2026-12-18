// Tests for the SCHEDULED sidebar UX PR (Backend follow-ups):
//   1. createScheduledThread honored on the NATIVE harness tool path.
//   2. Deleting a scheduled task cleans up its orphaned 0-turn
//      kind="scheduled" thread (but never a thread with history).

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

func TestScheduleNativeToolCreateScheduledThreadSpawnsStandaloneThread(t *testing.T) {
	stub := newStubModel(t, 0)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, map[string]any{"title": "caller"})
	cid := str(th, "id")

	// The native tool schema AND MCP bridge must advertise
	// createScheduledThread as an OPTIONAL property (D57 §4.1) — without it a
	// native caller had no advertised way to opt IN and the arg was silently
	// ignored.
	tool := &scheduleTaskTool{server: h.srv, threadID: cid}
	reg := toolpkg.NewRegistry()
	reg.Register(tool)

	defs := toolDefsFor(reg)
	if len(defs) != 1 {
		t.Fatalf("toolDefsFor len = %d, want 1", len(defs))
	}
	if _, ok := defs[0].Function.Parameters.Properties["createScheduledThread"]; !ok {
		t.Fatalf("toolDefsFor missing optional property createScheduledThread: %+v", defs[0].Function.Parameters.Properties)
	}
	if slices.Contains(defs[0].Function.Parameters.Required, "createScheduledThread") {
		t.Fatalf("toolDefsFor must not mark createScheduledThread required: %v", defs[0].Function.Parameters.Required)
	}

	schemas := mcpToolSchemas(reg)
	if len(schemas) != 1 {
		t.Fatalf("mcpToolSchemas len = %d, want 1", len(schemas))
	}
	inputSchema := schemas[0]["inputSchema"].(map[string]any)
	props := inputSchema["properties"].(map[string]any)
	if _, ok := props["createScheduledThread"]; !ok {
		t.Fatalf("mcpToolSchemas missing optional property createScheduledThread: %+v", props)
	}
	if reqList, hasReq := inputSchema["required"].([]string); hasReq && slices.Contains(reqList, "createScheduledThread") {
		t.Fatalf("mcpToolSchemas must not mark createScheduledThread required: %v", reqList)
	}

	for _, tc := range []struct {
		name string
		val  any
		cid  string
	}{
		{name: "bool_true", val: true, cid: "cid-native-dedicated-bool"},
		{name: "string_true", val: "true", cid: "cid-native-dedicated-str"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := tool.Execute(map[string]interface{}{
				"title":                 "Dedicated sweep " + tc.name,
				"prompt":                "Run the dedicated sweep",
				"createScheduledThread": tc.val,
				"schedule": map[string]any{
					"type":    "interval",
					"everyMs": float64(3600_000),
				},
				"clientRequestId": tc.cid,
			})
			if res.Error != "" {
				t.Fatalf("schedule_task error: %s", res.Error)
			}
			var out struct {
				ScheduledTaskID string `json:"scheduledTaskId"`
				BoundThreadID   string `json:"boundThreadId"`
				BindToCurrent   bool   `json:"bindToCurrentThread"`
			}
			if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
				t.Fatalf("unmarshal schedule_task output: %v", err)
			}
			if out.BoundThreadID == "" || out.BoundThreadID == cid {
				t.Fatalf("task must be bound to a dedicated thread, not the caller: %+v", out)
			}
			dedicated, ok := h.srv.store.GetThread(out.BoundThreadID)
			if !ok {
				t.Fatalf("dedicated thread %s missing from store", out.BoundThreadID)
			}
			if dedicated.Kind != storepkg.ThreadKindScheduled {
				t.Fatalf("dedicated thread kind = %q, want scheduled", dedicated.Kind)
			}
			if dedicated.LaunchedByThreadID != nil && *dedicated.LaunchedByThreadID != "" {
				t.Fatalf("dedicated thread must be standalone: launched_by_thread_id = %q", *dedicated.LaunchedByThreadID)
			}
			task, ok := h.srv.store.GetScheduledTask(out.ScheduledTaskID)
			if !ok || task.BoundThreadID == nil || *task.BoundThreadID != out.BoundThreadID {
				t.Fatalf("task not bound to dedicated thread up front: %+v ok=%v", task, ok)
			}
			// The caller's own thread must be untouched: not bound, not archived.
			callerTh, ok := h.srv.store.GetThread(cid)
			if !ok || callerTh.ArchivedAt != nil {
				t.Fatalf("caller thread touched: %+v ok=%v", callerTh, ok)
			}
		})
	}
}

func TestScheduleDeleteCleansUpEmptyScheduledThread(t *testing.T) {
	stub := newStubModel(t, 0)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, map[string]any{"title": "caller"})
	cid := str(th, "id")

	// (a) A 0-turn kind="scheduled" thread is archived when the task is
	// deleted via the REST handler.
	taskA, err := h.srv.createScheduledTask(context.Background(), createScheduledTaskInput{
		ProjectID:             pid,
		CallingThreadID:       cid,
		Title:                 "Task A",
		Prompt:                "Run A",
		Schedule:              map[string]any{"type": "interval", "everyMs": float64(3600_000)},
		CreateScheduledThread: true,
		ClientRequestID:       "cid-delete-a",
	})
	if err != nil {
		t.Fatalf("createScheduledTask A: %v", err)
	}
	if taskA.Task.BoundThreadID == nil {
		t.Fatalf("task A must be bound to its dedicated thread: %+v", taskA.Task)
	}
	boundA := *taskA.Task.BoundThreadID
	code, _ := h.reqJSON(http.MethodDelete, "/api/v1/scheduled-tasks/"+taskA.Task.ID, nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete task A = %d", code)
	}
	gotA, ok := h.srv.store.GetThread(boundA)
	if !ok {
		t.Fatalf("thread %s vanished entirely (want archived)", boundA)
	}
	if gotA.ArchivedAt == nil {
		t.Fatal("0-turn dedicated scheduled thread must be archived when its task is deleted")
	}

	// (b) A kind="scheduled" thread that ALREADY has a turn keeps its
	// conversation history on task delete.
	resB := h.createThreadOrDie(t, pid, "Dedicated B", storepkg.ThreadKindScheduled)
	turn, err := h.srv.store.CreateTurn(storepkg.Turn{
		ThreadID:   resB.ID,
		Model:      "qwen",
		AccessMode: "standard",
		State:      "finished",
	})
	if err != nil {
		t.Fatalf("create turn: %v", err)
	}
	if _, err := h.srv.store.CreateMessage(storepkg.Message{ThreadID: resB.ID, TurnID: turn.ID, Role: "user", Text: "history"}); err != nil {
		t.Fatalf("create message: %v", err)
	}
	taskB, err := h.srv.createScheduledTask(context.Background(), createScheduledTaskInput{
		ProjectID:       pid,
		CallingThreadID: cid,
		Title:           "Task B",
		Prompt:          "Run B",
		Schedule:        map[string]any{"type": "interval", "everyMs": float64(3600_000)},
	})
	if err != nil {
		t.Fatalf("createScheduledTask B: %v", err)
	}
	// Rebind task B manually to the history-bearing thread.
	id := resB.ID
	if err := h.srv.store.UpdateScheduledTaskBinding(taskB.Task.ID, &id, true); err != nil {
		t.Fatalf("UpdateScheduledTaskBinding: %v", err)
	}
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/scheduled-tasks/"+taskB.Task.ID, nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete task B = %d", code)
	}
	gotB, ok := h.srv.store.GetThread(resB.ID)
	if !ok {
		t.Fatalf("history-bearing thread %s vanished", resB.ID)
	}
	if gotB.ArchivedAt != nil {
		t.Fatal("thread with a turn must NOT be archived on task delete")
	}
	if len(h.srv.store.ListTurns(resB.ID)) == 0 {
		t.Fatal("conversation history lost on task delete")
	}

	// (c) A shared 0-turn kind="scheduled" thread still referenced by a second
	// scheduled task must NOT be archived when the first task is deleted.
	sharedRes := h.createThreadOrDie(t, pid, "Shared scheduled", storepkg.ThreadKindScheduled)
	sharedID := sharedRes.ID
	taskC1, err := h.srv.createScheduledTask(context.Background(), createScheduledTaskInput{
		ProjectID:       pid,
		CallingThreadID: cid,
		Title:           "Task C1",
		Prompt:          "Run C1",
		Schedule:        map[string]any{"type": "interval", "everyMs": float64(3600_000)},
		ClientRequestID: "cid-delete-c1",
	})
	if err != nil {
		t.Fatalf("createScheduledTask C1: %v", err)
	}
	taskC2, err := h.srv.createScheduledTask(context.Background(), createScheduledTaskInput{
		ProjectID:       pid,
		CallingThreadID: cid,
		Title:           "Task C2",
		Prompt:          "Run C2",
		Schedule:        map[string]any{"type": "interval", "everyMs": float64(3600_000)},
		ClientRequestID: "cid-delete-c2",
	})
	if err != nil {
		t.Fatalf("createScheduledTask C2: %v", err)
	}
	if err := h.srv.store.UpdateScheduledTaskBinding(taskC1.Task.ID, &sharedID, true); err != nil {
		t.Fatalf("UpdateScheduledTaskBinding C1: %v", err)
	}
	if err := h.srv.store.UpdateScheduledTaskBinding(taskC2.Task.ID, &sharedID, true); err != nil {
		t.Fatalf("UpdateScheduledTaskBinding C2: %v", err)
	}
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/scheduled-tasks/"+taskC1.Task.ID, nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete task C1 = %d", code)
	}
	gotShared, ok := h.srv.store.GetThread(sharedID)
	if !ok {
		t.Fatalf("shared scheduled thread %s vanished", sharedID)
	}
	if gotShared.ArchivedAt != nil {
		t.Fatal("shared 0-turn kind=scheduled thread referenced by another task must NOT be archived")
	}
	// Once the final referencing task is also deleted, the 0-turn thread is archived.
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/scheduled-tasks/"+taskC2.Task.ID, nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete task C2 = %d", code)
	}
	gotSharedAfter, ok := h.srv.store.GetThread(sharedID)
	if !ok || gotSharedAfter.ArchivedAt == nil {
		t.Fatalf("0-turn shared thread must be archived after last referencing task is deleted: %+v ok=%v", gotSharedAfter, ok)
	}
}

func (h *testServer) createThreadOrDie(t *testing.T, projectID, title, kind string) storepkg.Thread {
	t.Helper()
	th, err := h.srv.createThread(context.Background(), projectID, createThreadRequest{
		Title: title,
		Kind:  kind,
	})
	if err != nil {
		t.Fatalf("create %s thread: %v", kind, err)
	}
	return th
}
