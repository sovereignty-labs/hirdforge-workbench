// P13 (D44) agent scheduling tools (depth-0 only):
//
//   - schedule_task
//   - list_scheduled_tasks
//   - update_scheduled_task
//   - delete_scheduled_task
//   - run_scheduled_task_now
package main

import (
	"context"
	"strconv"
	"strings"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	scheduleTaskToolName        = "schedule_task"
	listScheduledTasksToolName  = "list_scheduled_tasks"
	updateScheduledTaskToolName = "update_scheduled_task"
	deleteScheduledTaskToolName = "delete_scheduled_task"
	runScheduledTaskNowToolName = "run_scheduled_task_now"
)

func argStrAny(args map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func argBoolPtr(args map[string]interface{}, keys ...string) *bool {
	for _, k := range keys {
		raw, ok := args[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case bool:
			b := v
			return &b
		case string:
			if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
				return &b
			}
		}
	}
	return nil
}

// argBoolAny reads the first present boolean (snake_case aliases included).
func argBoolAny(args map[string]interface{}, keys ...string) bool {
	if b := argBoolPtr(args, keys...); b != nil {
		return *b
	}
	return false
}

// --- schedule_task ----------------------------------------------------------

type scheduleTaskTool struct {
	server   *Server
	threadID string
}

func (t *scheduleTaskTool) Name() string { return scheduleTaskToolName }

func (t *scheduleTaskTool) Description() string {
	return "Create a persistent scheduled task (interval, fixed_time, or webhook) that survives server restarts. For signed webhooks, call request_secret first and pass signature.secretRef (raw signature.secret is refused). Optional arguments: title (string), projectId (string, defaults to current thread's project), bindToCurrentThread (bool, defaults to true in same project; false spawns a fresh thread per run), createScheduledThread (bool, opt IN a dedicated kind=\"scheduled\" thread bound to the task — wins over bindToCurrentThread), enabled (bool, default true), clientRequestId (string, idempotency key)."
}

func (t *scheduleTaskTool) Parameters() map[string]string {
	return map[string]string{
		"prompt":   "Prompt executed when the schedule triggers (for webhooks, supports {{body.path}}, {{headers.name}}, {{query.name}}, {{body}}, {{request}})",
		"schedule": "Schedule JSON object (or JSON string): {type:'interval', everyMs:>=60000} | {type:'fixed_time', timeOfDay:'HH:MM', timesOfDay?:['HH:MM',...], weekdays?:[0..6], timezone?:IANA} | {type:'webhook', maxDeliveryAgeMinutes?:1..1440, signature?:{header, encoding:'hex'|'base64', prefix, secretRef}}. timesOfDay allows up to 12 daily times; timeOfDay stays the first sorted time.",
	}
}

// OptionalParameters documents the non-required arguments on the native tool
// schema (D57 §4.1) and the MCP tools/list bridge. Every Parameters() key is
// advertised as REQUIRED, so optional knobs only reach the model when they
// are declared here: without createScheduledThread on the native schema, a
// native-harness caller had no advertised way to opt a task into its own
// dedicated kind="scheduled" thread and the argument was silently ignored
// (the task bound to the caller's own thread instead).
func (t *scheduleTaskTool) OptionalParameters() map[string]string {
	return map[string]string{
		"title":                 "Human-readable task title (defaults to a title derived from the prompt)",
		"projectId":             "Project to schedule in (defaults to the current thread's project)",
		"bindToCurrentThread":   "Bind the task to the calling thread instead of spawning a fresh thread per run (defaults to true in the same project)",
		"createScheduledThread": "Opt IN a dedicated kind=\"scheduled\" thread bound to the task up front; wins over bindToCurrentThread so the task never runs on the caller's own thread",
		"enabled":               "Whether the task starts enabled (default true)",
		"clientRequestId":       "Idempotency key: a repeat with the same key returns the existing task",
	}
}

// ParameterSchemas declares the typed JSON Schema of the boolean knobs so
// local models serialize them natively instead of as strings.
func (t *scheduleTaskTool) ParameterSchemas() map[string]toolpkg.PropertySchema {
	return map[string]toolpkg.PropertySchema{
		"bindToCurrentThread":   {Type: "boolean"},
		"createScheduledThread": {Type: "boolean"},
		"enabled":               {Type: "boolean"},
	}
}

func (t *scheduleTaskTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	prompt := argStrAny(args, "prompt")
	if prompt == "" {
		return toolpkg.ToolResult{Error: "prompt is required"}
	}
	res, err := t.server.createScheduledTask(context.Background(), createScheduledTaskInput{
		ProjectID:           argStrAny(args, "projectId", "project_id"),
		CallingThreadID:     t.threadID,
		Title:               argStrAny(args, "title"),
		Prompt:              prompt,
		Schedule:            args["schedule"],
		BindToCurrentThread: argBoolPtr(args, "bindToCurrentThread", "bind_to_current_thread"),
		// Backend PR A: opt IN a dedicated kind="scheduled" thread for the task.
		CreateScheduledThread: argBoolAny(args, "createScheduledThread", "create_scheduled_thread"),
		Enabled:               argBoolPtr(args, "enabled"),
		ClientRequestID:       argStrAny(args, "clientRequestId", "client_request_id"),
	})
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	out := map[string]any{
		"scheduledTaskId":     res.Task.ID,
		"title":               res.Task.Title,
		"projectId":           res.Task.ProjectID,
		"scheduleType":        res.Task.ScheduleType,
		"enabled":             res.Task.Enabled,
		"bindToCurrentThread": res.Task.BindToCurrentThread,
		"signatureConfigured": res.Task.SignatureConfigured(),
		"existing":            res.Existing,
	}
	if res.Task.BoundThreadID != nil {
		out["boundThreadId"] = *res.Task.BoundThreadID
	}
	if res.Task.NextRunAt != nil {
		out["nextRunAt"] = *res.Task.NextRunAt
	}
	if res.WebhookPath != "" {
		out["webhookPath"] = res.WebhookPath
	}
	if res.WebhookURL != "" {
		out["webhookUrl"] = res.WebhookURL
	}
	if res.Notice != "" {
		out["notice"] = res.Notice
	}
	return jsonToolOutput(out)
}

// --- list_scheduled_tasks ---------------------------------------------------

type listScheduledTasksTool struct {
	server   *Server
	threadID string
}

func (t *listScheduledTasksTool) Name() string { return listScheduledTasksToolName }

func (t *listScheduledTasksTool) Description() string {
	return "List persistent scheduled tasks for a project (defaults to the current thread's project). Optional arguments: projectId (string)."
}

func (t *listScheduledTasksTool) Parameters() map[string]string {
	return map[string]string{}
}

func (t *listScheduledTasksTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	projectID := argStrAny(args, "projectId", "project_id")
	if projectID == "" {
		if th, ok := t.server.store.GetThread(t.threadID); ok {
			projectID = th.ProjectID
		}
	}
	tasks := t.server.store.ListScheduledTasks(projectID)
	views := make([]scheduledTaskView, 0, len(tasks))
	for _, task := range tasks {
		views = append(views, toScheduledTaskView(task))
	}
	return jsonToolOutput(map[string]any{
		"projectId": projectID,
		"tasks":     views,
	})
}

// --- update_scheduled_task --------------------------------------------------

type updateScheduledTaskTool struct {
	server   *Server
	threadID string
}

func (t *updateScheduledTaskTool) Name() string { return updateScheduledTaskToolName }

func (t *updateScheduledTaskTool) Description() string {
	return "Partially update an existing scheduled task (title, prompt, schedule, enabled, bindToCurrentThread). Updating a webhook's signature without secretRef preserves the existing keychain secret; passing a new secretRef rotates it; passing signature:null removes signature enforcement."
}

func (t *updateScheduledTaskTool) Parameters() map[string]string {
	return map[string]string{
		"scheduledTaskId": "Scheduled task id returned by schedule_task or list_scheduled_tasks",
	}
}

func (t *updateScheduledTaskTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	taskID := argStrAny(args, "scheduledTaskId", "scheduled_task_id", "taskId", "task_id")
	if taskID == "" {
		return toolpkg.ToolResult{Error: "scheduledTaskId is required"}
	}
	if err := t.server.checkScheduledTaskProjectAccess(t.threadID, taskID, "update_scheduled_task"); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	in := updateScheduledTaskInput{
		CallingThreadID:     t.threadID,
		Enabled:             argBoolPtr(args, "enabled"),
		BindToCurrentThread: argBoolPtr(args, "bindToCurrentThread", "bind_to_current_thread"),
	}
	if rawTitle, ok := args["title"].(string); ok {
		in.Title = &rawTitle
	}
	if rawPrompt, ok := args["prompt"].(string); ok {
		in.Prompt = &rawPrompt
	}
	if rawSched, ok := args["schedule"]; ok && rawSched != nil {
		in.Schedule = rawSched
		in.HasSchedule = true
	}

	updated, rawTok, err := t.server.updateScheduledTask(context.Background(), taskID, in)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	out := map[string]any{
		"scheduledTask": toScheduledTaskView(updated),
	}
	if rawTok != "" {
		out["webhookPath"] = "/webhooks/" + rawTok
		if t.server.cfg.PublicURL != "" {
			out["webhookUrl"] = t.server.cfg.PublicURL + "/webhooks/" + rawTok
		}
	}
	return jsonToolOutput(out)
}

// --- delete_scheduled_task --------------------------------------------------

type deleteScheduledTaskTool struct {
	server   *Server
	threadID string
}

func (t *deleteScheduledTaskTool) Name() string { return deleteScheduledTaskToolName }

func (t *deleteScheduledTaskTool) Description() string {
	return "Permanently delete a scheduled task, stop all future runs immediately, and remove any associated webhook signing secret from the OS keychain."
}

func (t *deleteScheduledTaskTool) Parameters() map[string]string {
	return map[string]string{
		"scheduledTaskId": "Scheduled task id to delete",
	}
}

func (t *deleteScheduledTaskTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	taskID := argStrAny(args, "scheduledTaskId", "scheduled_task_id", "taskId", "task_id")
	if taskID == "" {
		return toolpkg.ToolResult{Error: "scheduledTaskId is required"}
	}
	if err := t.server.checkScheduledTaskProjectAccess(t.threadID, taskID, "delete_scheduled_task"); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	deleted, err := t.server.deleteScheduledTask(context.Background(), taskID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"deleted":         true,
		"scheduledTaskId": deleted.ID,
		"title":           deleted.Title,
	})
}

// --- run_scheduled_task_now -------------------------------------------------

type runScheduledTaskNowTool struct {
	server   *Server
	threadID string
}

func (t *runScheduledTaskNowTool) Name() string { return runScheduledTaskNowToolName }

func (t *runScheduledTaskNowTool) Description() string {
	return "Trigger one immediate manual run of a scheduled task right now without changing its recurring schedule."
}

func (t *runScheduledTaskNowTool) Parameters() map[string]string {
	return map[string]string{
		"taskId": "Scheduled task id to trigger immediately",
	}
}

func (t *runScheduledTaskNowTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	taskID := argStrAny(args, "taskId", "task_id", "scheduledTaskId", "scheduled_task_id")
	if taskID == "" {
		return toolpkg.ToolResult{Error: "taskId is required"}
	}
	if err := t.server.checkScheduledTaskProjectAccess(t.threadID, taskID, "run_scheduled_task_now"); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	run, err := t.server.runScheduledTaskNow(context.Background(), taskID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	out := map[string]any{
		"runId":  run.ID,
		"taskId": run.TaskID,
		"state":  run.State,
	}
	if run.ThreadID != nil {
		out["threadId"] = *run.ThreadID
	}
	if run.TurnID != nil {
		out["turnId"] = *run.TurnID
	}
	if run.Error != nil {
		out["error"] = *run.Error
	}
	return jsonToolOutput(out)
}
