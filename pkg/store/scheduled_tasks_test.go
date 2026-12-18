package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScheduledTasksCRUDAndClaimTick(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	t0 := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	ts0 := t0.Format(time.RFC3339)
	next1 := t0.Add(5 * time.Minute).Format(time.RFC3339)
	next2 := t0.Add(10 * time.Minute).Format(time.RFC3339)
	cid := "cid-sched-1"
	bt := "t_1_aaaa1111"

	task, existing, err := db.CreateScheduledTask(ScheduledTask{
		ProjectID:           "p_1_proj1111",
		BoundThreadID:       &bt,
		BindToCurrentThread: true,
		ClientRequestID:     &cid,
		Title:               "Check CI",
		Prompt:              "Check failing builds",
		ScheduleType:        ScheduleTypeInterval,
		ScheduleJSON:        `{"type":"interval","everyMs":300000}`,
		Enabled:             true,
		AccessMode:          "standard",
		HarnessID:           "native",
		NextRunAt:           &next1,
		CreatedAt:           ts0,
		UpdatedAt:           ts0,
	})
	if err != nil || existing || !strings.HasPrefix(task.ID, "st_1_") {
		t.Fatalf("CreateScheduledTask: task=%+v existing=%v err=%v", task, existing, err)
	}

	// Idempotency on (project_id, client_request_id).
	dup, existing, err := db.CreateScheduledTask(ScheduledTask{
		ProjectID:       "p_1_proj1111",
		ClientRequestID: &cid,
		Title:           "Different",
		Prompt:          "Different",
		ScheduleType:    ScheduleTypeInterval,
		ScheduleJSON:    `{"type":"interval","everyMs":300000}`,
		Enabled:         true,
	})
	if err != nil || !existing || dup.ID != task.ID {
		t.Fatalf("idempotent create mismatch: dup=%+v existing=%v err=%v", dup, existing, err)
	}

	// Due query respects nowTS.
	if due := db.ListDueScheduledTasks(ts0, 10); len(due) != 0 {
		t.Fatalf("expected 0 due at t0, got %d", len(due))
	}
	if due := db.ListDueScheduledTasks(next1, 10); len(due) != 1 || due[0].ID != task.ID {
		t.Fatalf("expected 1 due at next1, got %+v", due)
	}

	// Atomic claim advances next_run_at and creates pending run.
	run, claimed, err := db.ClaimScheduledTaskTick(task.ID, next1, next2, ScheduledTaskRun{
		TaskID:         task.ID,
		ProjectID:      task.ProjectID,
		Trigger:        ScheduleTriggerInterval,
		DedupeKey:      "timer:" + next1,
		RenderedPrompt: task.Prompt,
		ScheduledFor:   &next1,
		CreatedAt:      next1,
	})
	if err != nil || !claimed || !strings.HasPrefix(run.ID, "srn_1_") {
		t.Fatalf("ClaimScheduledTaskTick: run=%+v claimed=%v err=%v", run, claimed, err)
	}

	// Second claim with stale expectedNextRun is a no-op.
	if _, claimed2, err := db.ClaimScheduledTaskTick(task.ID, next1, next2, ScheduledTaskRun{
		TaskID:         task.ID,
		ProjectID:      task.ProjectID,
		Trigger:        ScheduleTriggerInterval,
		DedupeKey:      "timer:" + next1,
		RenderedPrompt: task.Prompt,
		CreatedAt:      next1,
	}); err != nil || claimed2 {
		t.Fatalf("expected second claim to be no-op, got claimed=%v err=%v", claimed2, err)
	}

	// Mark dispatched updates both run and task stats.
	if err := db.MarkScheduledRunDispatched(run.ID, task.ID, bt, "u_1_turn1111", next1); err != nil {
		t.Fatalf("MarkScheduledRunDispatched: %v", err)
	}
	gotTask, ok := db.GetScheduledTask(task.ID)
	if !ok || gotTask.RunCount != 1 || gotTask.LastRunStatus == nil || *gotTask.LastRunStatus != ScheduleRunDispatched {
		t.Fatalf("task stats after dispatch: %+v", gotTask)
	}
	if gotTask.NextRunAt == nil || *gotTask.NextRunAt != next2 {
		t.Fatalf("next_run_at = %v, want %s", gotTask.NextRunAt, next2)
	}

	// Delete removes task row while retaining historical run audit rows.
	deleted, err := db.DeleteScheduledTask(task.ID)
	if err != nil || deleted.ID != task.ID {
		t.Fatalf("DeleteScheduledTask: %+v (%v)", deleted, err)
	}
	if _, ok := db.GetScheduledTask(task.ID); ok {
		t.Fatal("deleted task still found")
	}
	if runs := db.ListScheduledTaskRuns(task.ID, 10); len(runs) != 1 {
		t.Fatalf("expected audit run history preserved after delete, got %d", len(runs))
	}
	if _, err := db.DeleteScheduledTask(task.ID); !errors.As(err, new(NotFound)) {
		t.Fatalf("expected NotFound on second delete, got %v", err)
	}
}

func TestScheduledTasksOverdueAdvanceAndPrune(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	past := t0.Format(time.RFC3339)
	nowT := t0.Add(40 * 24 * time.Hour)
	nowStr := nowT.Format(time.RFC3339)
	future := nowT.Add(5 * time.Minute).Format(time.RFC3339)

	task, _, err := db.CreateScheduledTask(ScheduledTask{
		ProjectID:    "p_1",
		Title:        "Overdue",
		Prompt:       "Run",
		ScheduleType: ScheduleTypeInterval,
		ScheduleJSON: `{"type":"interval","everyMs":300000}`,
		Enabled:      true,
		NextRunAt:    &past,
		CreatedAt:    past,
		UpdatedAt:    past,
	})
	if err != nil {
		t.Fatalf("CreateScheduledTask: %v", err)
	}

	adv, err := db.AdvanceOverdueScheduledTasks(nowStr, func(ScheduledTask) string { return future })
	if err != nil || adv != 1 {
		t.Fatalf("AdvanceOverdueScheduledTasks = %d (%v), want 1", adv, err)
	}
	got, _ := db.GetScheduledTask(task.ID)
	if got.NextRunAt == nil || *got.NextRunAt != future {
		t.Fatalf("next_run_at = %v, want %s", got.NextRunAt, future)
	}

	// Prune old non-pending runs older than 30 days, keeping pending and recent runs.
	oldRun, _, _ := db.CreateScheduledTaskRun(ScheduledTaskRun{
		TaskID: task.ID, ProjectID: "p_1", Trigger: ScheduleTriggerManual,
		DedupeKey: "old-1", State: ScheduleRunDispatched, RenderedPrompt: "old", CreatedAt: past,
	})
	_, _, _ = db.CreateScheduledTaskRun(ScheduledTaskRun{
		TaskID: task.ID, ProjectID: "p_1", Trigger: ScheduleTriggerManual,
		DedupeKey: "old-pending", State: ScheduleRunPending, RenderedPrompt: "pending", CreatedAt: past,
	})
	_, _, _ = db.CreateScheduledTaskRun(ScheduledTaskRun{
		TaskID: task.ID, ProjectID: "p_1", Trigger: ScheduleTriggerManual,
		DedupeKey: "recent-1", State: ScheduleRunDispatched, RenderedPrompt: "recent", CreatedAt: nowStr,
	})

	cutoff := nowT.Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	pruned, err := db.PruneOldScheduledRuns(cutoff)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneOldScheduledRuns = %d (%v), want 1 (run %s)", pruned, err, oldRun.ID)
	}
	if runs := db.ListScheduledTaskRuns(task.ID, 10); len(runs) != 2 {
		t.Fatalf("remaining runs = %d, want 2", len(runs))
	}
}

func TestV9ToV10MigrationAndReopenSeqs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(schemaDDL); err != nil {
		t.Fatalf("schemaDDL: %v", err)
	}
	for _, m := range [][]string{v4Migration, v5Migration, v6Migration, v7Migration, v8Migration, v9Migration} {
		for _, stmt := range m {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("v9 stmt: %v", err)
			}
		}
	}
	if _, err := raw.Exec(`PRAGMA user_version = 9`); err != nil {
		t.Fatalf("set user_version=9: %v", err)
	}
	_ = raw.Close()

	db, err := New(path)
	if err != nil {
		t.Fatalf("New v9->v10: %v", err)
	}
	var v int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("user_version = %d (%v), want %d", v, err, schemaVersion)
	}

	task, _, err := db.CreateScheduledTask(ScheduledTask{
		ProjectID: "p_mig", Title: "T1", Prompt: "P1",
		ScheduleType: ScheduleTypeWebhook, ScheduleJSON: `{"type":"webhook"}`, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateScheduledTask: %v", err)
	}
	_, _, err = db.CreateScheduledTaskRun(ScheduledTaskRun{
		TaskID: task.ID, ProjectID: "p_mig", Trigger: ScheduleTriggerManual,
		DedupeKey: "m1", RenderedPrompt: "P1",
	})
	if err != nil {
		t.Fatalf("CreateScheduledTaskRun: %v", err)
	}
	_ = db.Close()

	db2, err := New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()

	task2, _, err := db2.CreateScheduledTask(ScheduledTask{
		ProjectID: "p_mig", Title: "T2", Prompt: "P2",
		ScheduleType: ScheduleTypeWebhook, ScheduleJSON: `{"type":"webhook"}`, Enabled: true,
	})
	if err != nil || !strings.HasPrefix(task2.ID, "st_2_") {
		t.Fatalf("expected st_2_* after reopen, got %+v (%v)", task2, err)
	}
	run2, _, err := db2.CreateScheduledTaskRun(ScheduledTaskRun{
		TaskID: task2.ID, ProjectID: "p_mig", Trigger: ScheduleTriggerManual,
		DedupeKey: "m2", RenderedPrompt: "P2",
	})
	if err != nil || !strings.HasPrefix(run2.ID, "srn_2_") {
		t.Fatalf("expected srn_2_* after reopen, got %+v (%v)", run2, err)
	}
}
