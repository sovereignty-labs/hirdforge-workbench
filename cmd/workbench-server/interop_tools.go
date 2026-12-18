// P16 (D46) agent tools:
//
//	Part A (cross-thread interop):
//	  - thread_list
//	  - thread_read
//	  - thread_send
//	  - thread_wait
//	  - thread_interrupt
//	Part B (durable pending user questions):
//	  - ask_user
//	  - pending_question_list
//	  - pending_question_respond
package main

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	threadListToolName             = "thread_list"
	threadReadToolName             = "thread_read"
	threadSendToolName             = "thread_send"
	threadWaitToolName             = "thread_wait"
	threadInterruptToolName        = "thread_interrupt"
	askUserToolName                = "ask_user"
	pendingQuestionListToolName    = "pending_question_list"
	pendingQuestionRespondToolName = "pending_question_respond"
)

// --- 1. thread_list ---------------------------------------------------------

type threadListTool struct {
	server   *Server
	threadID string
}

func (t *threadListTool) Name() string { return threadListToolName }
func (t *threadListTool) Description() string {
	return "List threads in a project, newest first. Optional arguments: projectId (defaults to calling thread's project), includeSubagents (boolean, default false), includeActiveSubagents (boolean, default false; when true, includes active/held/waiting/failed task subagents even when includeSubagents is false), archived (boolean, default false), statuses (array or comma-separated subset of idle|running|held|waiting), titleContains (substring filter), limit (number 1..100, default 25)."
}
func (t *threadListTool) Parameters() map[string]string {
	return map[string]string{}
}

// OptionalParameters declares thread_list's filters in the MCP tools/list
// schema so orchestrators can discover them without reading the description.
func (t *threadListTool) OptionalParameters() map[string]string {
	return map[string]string{
		"projectId":              "project ID (defaults to calling thread's project)",
		"includeSubagents":       "boolean, default false: include subagent threads",
		"includeActiveSubagents": "boolean, default false: include active/held/waiting/failed task subagents even when includeSubagents is false",
		"archived":               "boolean, default false: list archived threads",
		"statuses":               "array or comma-separated subset of idle|running|held|waiting",
		"titleContains":          "substring filter on thread title",
		"limit":                  "number 1..100, default 25",
	}
}

func (t *threadListTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	projectID := parseOptionalString(args, "projectId", "project_id")
	if projectID == "" {
		caller, ok := t.server.store.GetThread(t.threadID)
		if !ok {
			return toolpkg.ToolResult{Error: "calling thread not found"}
		}
		projectID = caller.ProjectID
	} else {
		if _, ok := t.server.store.GetProject(projectID); !ok {
			return toolpkg.ToolResult{Error: "project " + projectID + " not found"}
		}
	}

	includeSubagents := parseOptionalBool(args, false, "includeSubagents", "include_subagents")
	includeActiveSubagents := parseOptionalBool(args, false, "includeActiveSubagents", "include_active_subagents")
	archived := parseOptionalBool(args, false, "archived")
	titleContains := strings.ToLower(strings.TrimSpace(parseOptionalString(args, "titleContains", "title_contains")))
	statuses := parseOptionalStringSet(args, "statuses", "status")
	limit, err := parseOptionalInt64(args, "limit")
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if limit <= 0 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}

	all := t.server.store.ListThreads(projectID)
	// Sort newest first by created_at DESC, id DESC.
	sort.Slice(all, func(i, j int) bool {
		if all[i].CreatedAt != all[j].CreatedAt {
			return all[i].CreatedAt > all[j].CreatedAt
		}
		return all[i].ID > all[j].ID
	})

	type item struct {
		ID                   string  `json:"id"`
		ProjectID            string  `json:"projectId"`
		Title                string  `json:"title"`
		Branch               string  `json:"branch"`
		AccessMode           string  `json:"accessMode"`
		Status               string  `json:"status"`
		ParentThreadID       *string `json:"parentThreadId,omitempty"`
		LaunchedByThreadID   *string `json:"launchedByThreadId,omitempty"`
		IsSubagent           bool    `json:"isSubagent,omitempty"`
		AutoHideOnComplete   bool    `json:"autoHideOnComplete,omitempty"`
		SubagentStatus       string  `json:"subagentStatus,omitempty"`
		ArchivedAt           *string `json:"archivedAt,omitempty"`
		PendingQuestionCount int     `json:"pendingQuestionCount"`
		CreatedAt            string  `json:"createdAt"`
	}

	out := make([]item, 0, len(all))
	for _, th := range all {
		if archived {
			if th.ArchivedAt == nil {
				continue
			}
		} else {
			if th.ArchivedAt != nil {
				continue
			}
		}
		annotated := t.server.annotateThread(th)
		if !includeSubagents && th.ParentThreadID != nil && *th.ParentThreadID != "" {
			if !includeActiveSubagents || !isSubagentActiveOrAttention(annotated) {
				continue
			}
		}
		if titleContains != "" && !strings.Contains(strings.ToLower(th.Title), titleContains) {
			continue
		}
		st, pq := t.server.threadLiveStatus(th.ID)
		if len(statuses) > 0 && !statuses[st] {
			continue
		}
		out = append(out, item{
			ID:                   th.ID,
			ProjectID:            th.ProjectID,
			Title:                th.Title,
			Branch:               th.Branch,
			AccessMode:           th.AccessMode,
			Status:               st,
			ParentThreadID:       th.ParentThreadID,
			LaunchedByThreadID:   th.LaunchedByThreadID,
			IsSubagent:           annotated.IsSubagent,
			AutoHideOnComplete:   annotated.AutoHideOnComplete,
			SubagentStatus:       annotated.SubagentStatus,
			ArchivedAt:           th.ArchivedAt,
			PendingQuestionCount: pq,
			CreatedAt:            th.CreatedAt,
		})
		if int64(len(out)) >= limit {
			break
		}
	}

	return jsonToolOutput(map[string]any{
		"projectId": projectID,
		"threads":   out,
		"count":     len(out),
	})
}

// threadLiveStatus computes a thread's coarse status for thread_list / thread_read:
// held > waiting > running > idle.
func (s *Server) threadLiveStatus(threadID string) (status string, pendingQuestions int) {
	pendingQuestions = s.store.CountPendingUserQuestions(threadID)
	hasHeld := false
	if s.decisions != nil {
		for _, rec := range s.decisions.list(threadID) {
			if rec.Status == statusPending {
				hasHeld = true
				break
			}
		}
	}
	_, live := s.runningSession(threadID)
	switch {
	case hasHeld:
		return "held", pendingQuestions
	case pendingQuestions > 0:
		return "waiting", pendingQuestions
	case live:
		return "running", pendingQuestions
	default:
		return "idle", pendingQuestions
	}
}

// --- 2. thread_read ---------------------------------------------------------

type threadReadTool struct {
	server *Server
}

func (t *threadReadTool) Name() string { return threadReadToolName }
func (t *threadReadTool) Description() string {
	return "Read another thread's metadata, live run status, and paginated turns/messages. Optional arguments: view ('messages' default or 'activity' to include tool lines), afterTurn (0-based integer cursor, default 0), limit (1..100, default 20), maxCharsPerItem (100..50000, default 8000)."
}
func (t *threadReadTool) Parameters() map[string]string {
	return map[string]string{
		"threadId": "ID of the thread to read",
	}
}

// OptionalParameters declares the optional pagination/verbosity knobs in the
// MCP tools/list schema (they must NOT be required) so orchestrators can see
// a subagent's live tool lines via view=activity.
func (t *threadReadTool) OptionalParameters() map[string]string {
	return map[string]string{
		"view":            "'messages' (default) or 'activity' to include tool lines",
		"afterTurn":       "0-based turn cursor, default 0",
		"limit":           "number of turns to return (1..100, default 20)",
		"maxCharsPerItem": "truncate message/tool-line payloads at this many characters (100..50000, default 8000)",
	}
}

func (t *threadReadTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	threadID := parseOptionalString(args, "threadId", "thread_id")
	if threadID == "" {
		return toolpkg.ToolResult{Error: "threadId is required"}
	}
	th, ok := t.server.store.GetThread(threadID)
	if !ok {
		return toolpkg.ToolResult{Error: "thread " + threadID + " not found"}
	}

	view := strings.ToLower(strings.TrimSpace(parseOptionalString(args, "view")))
	if view == "" {
		view = "messages"
	}
	if view != "messages" && view != "activity" {
		return toolpkg.ToolResult{Error: "view must be 'messages' or 'activity'"}
	}

	afterTurn, err := parseOptionalInt64(args, "afterTurn", "after_turn")
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if afterTurn < 0 {
		afterTurn = 0
	}
	limit, err := parseOptionalInt64(args, "limit")
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	maxChars, err := parseOptionalInt64(args, "maxCharsPerItem", "max_chars_per_item")
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if maxChars <= 0 {
		maxChars = 8000
	}
	if maxChars > 50000 {
		maxChars = 50000
	}

	mv := t.server.messagesView(th)
	msgsByTurn := make(map[string][]map[string]any)
	for _, m := range mv.Messages {
		text := m.Text
		truncated := false
		if int64(len(text)) > maxChars {
			text = text[:maxChars] + "…(truncated)"
			truncated = true
		}
		entry := map[string]any{
			"id":        m.ID,
			"role":      m.Role,
			"text":      text,
			"createdAt": m.CreatedAt,
		}
		if truncated {
			entry["truncated"] = true
		}
		msgsByTurn[m.TurnID] = append(msgsByTurn[m.TurnID], entry)
	}

	totalTurns := len(mv.Turns)
	start := int(afterTurn)
	if start > totalTurns {
		start = totalTurns
	}
	end := start + int(limit)
	if end > totalTurns {
		end = totalTurns
	}

	turnOut := make([]map[string]any, 0, end-start)
	for idx := start; idx < end; idx++ {
		tr := mv.Turns[idx]
		entry := map[string]any{
			"index":      idx,
			"id":         tr.ID,
			"state":      tr.State,
			"model":      tr.Model,
			"accessMode": tr.AccessMode,
			"startedAt":  tr.StartedAt,
			"finishedAt": tr.FinishedAt,
			"messages":   msgsByTurn[tr.ID],
		}
		if entry["messages"] == nil {
			entry["messages"] = []map[string]any{}
		}
		if tr.StopReason != nil && *tr.StopReason != "" {
			entry["stopReason"] = *tr.StopReason
		}
		if view == "activity" {
			lines := make([]map[string]any, 0, len(tr.ToolLines))
			for _, tl := range tr.ToolLines {
				raw := string(tl.Payload)
				if int64(len(raw)) > maxChars {
					raw = raw[:maxChars] + "…(truncated)"
				}
				lines = append(lines, map[string]any{
					"ts":      tl.TS,
					"kind":    tl.Kind,
					"payload": raw,
				})
			}
			entry["toolLines"] = lines
		}
		turnOut = append(turnOut, entry)
	}

	status, pendingQuestions := t.server.threadLiveStatus(th.ID)
	return jsonToolOutput(map[string]any{
		"thread": map[string]any{
			"id":                   th.ID,
			"projectId":            th.ProjectID,
			"title":                th.Title,
			"branch":               th.Branch,
			"accessMode":           th.AccessMode,
			"status":               status,
			"archivedAt":           th.ArchivedAt,
			"pendingQuestionCount": pendingQuestions,
			"createdAt":            th.CreatedAt,
		},
		"view":          view,
		"totalTurns":    totalTurns,
		"turns":         turnOut,
		"nextAfterTurn": end,
		"hasMore":       end < totalTurns,
	})
}

// --- 3. thread_send ---------------------------------------------------------

type threadSendTool struct {
	server   *Server
	threadID string
	ctx      context.Context
}

func (t *threadSendTool) Name() string { return threadSendToolName }
func (t *threadSendTool) Description() string {
	return "Send a message to another thread. threadId may also be a standing Tomte's ID (tomte_*), which resolves to that Tomte's backing thread. Cannot target the calling thread itself or a thread with a broader access_mode. Optional arguments: mode ('auto' default | 'queue' | 'steer' | 'restart'), clientRequestId (idempotency key)."
}
func (t *threadSendTool) Parameters() map[string]string {
	return map[string]string{
		"threadId": "Target thread ID, or a standing Tomte's ID (tomte_*) to message that Tomte's backing thread",
		"message":  "Message text to deliver to the target thread",
	}
}

// OptionalParameters declares thread_send's delivery knobs in the MCP schema.
func (t *threadSendTool) OptionalParameters() map[string]string {
	return map[string]string{
		"mode":            "'auto' (default) | 'queue' | 'steer' | 'restart'",
		"clientRequestId": "idempotency key: a repeat with the same key does not start a second turn",
	}
}

func (t *threadSendTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	targetID := parseOptionalString(args, "threadId", "thread_id")
	message := parseOptionalString(args, "message", "text")
	mode := parseOptionalString(args, "mode")
	clientReqID := parseOptionalString(args, "clientRequestId", "client_request_id")

	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := t.server.sendToThread(ctx, t.threadID, targetID, message, mode, clientReqID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	out := map[string]any{
		"sendId":         res.Record.ID,
		"senderThreadId": res.Record.SenderThreadID,
		"targetThreadId": res.Record.TargetThreadID,
		"mode":           res.Record.Mode,
		"delivery":       res.Record.Delivery,
		"idempotent":     res.Idempotent,
		"createdAt":      res.Record.CreatedAt,
	}
	if res.Record.TurnID != nil {
		out["turnId"] = *res.Record.TurnID
	}
	return jsonToolOutput(out)
}

// --- 4. thread_wait ---------------------------------------------------------

type threadWaitTool struct {
	server *Server
	ctx    context.Context
}

func (t *threadWaitTool) Name() string { return threadWaitToolName }
func (t *threadWaitTool) Description() string {
	return "Wait until a target thread's active session reaches a terminal state (returns immediately if idle). On timeout returns {timedOut: true} without interrupting the target thread. Optional argument: timeoutMs (number, default 30000, max 300000)."
}
func (t *threadWaitTool) Parameters() map[string]string {
	return map[string]string{
		"threadId": "Target thread ID to wait on",
	}
}

// OptionalParameters declares thread_wait's timeout in the MCP schema.
func (t *threadWaitTool) OptionalParameters() map[string]string {
	return map[string]string{
		"timeoutMs": "max wait in milliseconds (default 30000, max 300000); on timeout returns {timedOut: true}",
	}
}

func (t *threadWaitTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	targetID := parseOptionalString(args, "threadId", "thread_id")
	timeoutMs, err := parseOptionalInt64(args, "timeoutMs", "timeout_ms")
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := t.server.waitForThread(ctx, targetID, timeoutMs)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(res)
}

// --- 5. thread_interrupt ----------------------------------------------------

type threadInterruptTool struct {
	server   *Server
	threadID string
	ctx      context.Context
}

func (t *threadInterruptTool) Name() string { return threadInterruptToolName }
func (t *threadInterruptTool) Description() string {
	return "Stop the active session on another thread. Refused if the target thread has a broader access_mode than the calling thread."
}
func (t *threadInterruptTool) Parameters() map[string]string {
	return map[string]string{
		"threadId": "Target thread ID to interrupt",
	}
}

func (t *threadInterruptTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	targetID := parseOptionalString(args, "threadId", "thread_id")
	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := t.server.interruptThread(ctx, t.threadID, targetID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(res)
}

// --- 6. ask_user ------------------------------------------------------------

type askUserTool struct {
	server    *Server
	threadID  string
	sessionID string
	ctx       context.Context
}

func (t *askUserTool) Name() string { return askUserToolName }
func (t *askUserTool) Description() string {
	return "Ask the operator 1-4 structured questions and pause until answered, cancelled, or timed out. Pass 'questions' as a JSON array (or JSON-encoded string) of {id, header?, question, options?: [{label, description?}], multiSelect?, allowCustom?}. Optional arguments: timeoutMs (1000..3600000, default 600000), clientRequestId (idempotency key)."
}
func (t *askUserTool) Parameters() map[string]string {
	return map[string]string{
		"questions": "JSON array of 1-4 question objects: [{id, header?, question, options?: [{label, description?}], multiSelect?, allowCustom?}]",
	}
}

// OptionalParameters declares ask_user's optional knobs in the MCP schema.
func (t *askUserTool) OptionalParameters() map[string]string {
	return map[string]string{
		"timeoutMs":       "max wait for answers in milliseconds (1000..3600000, default 600000)",
		"clientRequestId": "idempotency key so retries attach to the same question",
	}
}

func (t *askUserTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	items, err := parseQuestionsArg(args["questions"])
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	timeoutMs, err := parseOptionalInt64(args, "timeoutMs", "timeout_ms")
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	clientReqID := parseOptionalString(args, "clientRequestId", "client_request_id")

	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := t.server.askUser(ctx, t.threadID, t.sessionID, askUserInput{
		Questions:       items,
		TimeoutMs:       timeoutMs,
		ClientRequestID: clientReqID,
	})
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	out := map[string]any{
		"status":     res.Status,
		"questionId": res.QuestionID,
	}
	if res.Status == storepkg.QuestionStatusAnswered {
		out["answers"] = res.Answers
		if res.AnsweredBy != "" {
			out["answeredBy"] = res.AnsweredBy
		}
	} else if res.Reason != "" {
		out["reason"] = res.Reason
	}
	return jsonToolOutput(out)
}

func parseQuestionsArg(raw any) ([]QuestionItem, error) {
	if raw == nil {
		return nil, errInvalid("questions is required")
	}
	var bytes []byte
	switch v := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil, errInvalid("questions is required")
		}
		bytes = []byte(trimmed)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, errInvalid("questions must be a JSON array: " + err.Error())
		}
		bytes = b
	}
	var items []QuestionItem
	if err := json.Unmarshal(bytes, &items); err != nil {
		return nil, errInvalid("questions must be a JSON array of QuestionItem: " + err.Error())
	}
	return items, nil
}

// --- 7. pending_question_list -----------------------------------------------

type pendingQuestionListTool struct {
	server   *Server
	threadID string
}

func (t *pendingQuestionListTool) Name() string { return pendingQuestionListToolName }
func (t *pendingQuestionListTool) Description() string {
	return "List pending user questions on a thread (omitting threadId targets the calling thread). Only returns structured user_questions (uq_*); never includes policy permission holds or secret requests. Optional argument: threadId."
}
func (t *pendingQuestionListTool) Parameters() map[string]string {
	return map[string]string{}
}

// OptionalParameters declares pending_question_list's optional target in the
// MCP schema (omitting it targets the calling thread).
func (t *pendingQuestionListTool) OptionalParameters() map[string]string {
	return map[string]string{
		"threadId": "target thread ID (defaults to the calling thread)",
	}
}

func (t *pendingQuestionListTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	targetID := parseOptionalString(args, "threadId", "thread_id")
	if targetID == "" {
		targetID = t.threadID
	}
	if _, ok := t.server.store.GetThread(targetID); !ok {
		return toolpkg.ToolResult{Error: "thread " + targetID + " not found"}
	}
	rows := t.server.store.ListPendingUserQuestions(targetID)
	out := make([]UserQuestionView, 0, len(rows))
	for _, r := range rows {
		out = append(out, userQuestionToView(r))
	}
	return jsonToolOutput(map[string]any{
		"threadId":  targetID,
		"questions": out,
		"count":     len(out),
	})
}

// --- 8. pending_question_respond --------------------------------------------

type pendingQuestionRespondTool struct {
	server   *Server
	threadID string
}

func (t *pendingQuestionRespondTool) Name() string { return pendingQuestionRespondToolName }
func (t *pendingQuestionRespondTool) Description() string {
	return "Answer a pending user question (uq_*) on a thread, unblocking its ask_user call. Strictly refuses policy approval decisions (d_*) and secret requests (sr_*), and refuses targeting a thread with broader access_mode. Optional argument: threadId (defaults to calling thread)."
}
func (t *pendingQuestionRespondTool) Parameters() map[string]string {
	return map[string]string{
		"requestId": "Pending user question ID (uq_*)",
		"answers":   "JSON object mapping each question id to a string or array of strings",
	}
}

// OptionalParameters declares pending_question_respond's optional target in
// the MCP schema (defaults to the calling thread).
func (t *pendingQuestionRespondTool) OptionalParameters() map[string]string {
	return map[string]string{
		"threadId": "target thread ID (defaults to the calling thread)",
	}
}

func (t *pendingQuestionRespondTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	targetID := parseOptionalString(args, "threadId", "thread_id")
	if targetID == "" {
		targetID = t.threadID
	}
	reqID := parseOptionalString(args, "requestId", "request_id", "questionId", "question_id")
	if reqID == "" {
		return toolpkg.ToolResult{Error: "requestId is required"}
	}
	answers, err := parseAnswersArg(args["answers"])
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	caller, ok := t.server.store.GetThread(t.threadID)
	if !ok {
		return toolpkg.ToolResult{Error: "calling thread not found"}
	}
	view, err := t.server.respondUserQuestion(targetID, reqID, answers, "thread:"+t.threadID, &caller)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"question": view,
	})
}

func parseAnswersArg(raw any) (map[string]any, error) {
	if raw == nil {
		return nil, errInvalid("answers is required")
	}
	var bytes []byte
	switch v := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil, errInvalid("answers is required")
		}
		bytes = []byte(trimmed)
	case map[string]any:
		if len(v) == 0 {
			return nil, errInvalid("answers must be a non-empty object")
		}
		return v, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, errInvalid("answers must be a JSON object: " + err.Error())
		}
		bytes = b
	}
	var out map[string]any
	if err := json.Unmarshal(bytes, &out); err != nil {
		return nil, errInvalid("answers must be a JSON object: " + err.Error())
	}
	if len(out) == 0 {
		return nil, errInvalid("answers must be a non-empty object")
	}
	return out, nil
}

// --- Arg parsing helpers ----------------------------------------------------

func parseOptionalString(args map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if v, ok := args[k]; ok && v != nil {
			if s, ok := v.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func parseOptionalBool(args map[string]interface{}, def bool, keys ...string) bool {
	for _, k := range keys {
		raw, ok := args[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case bool:
			return v
		case string:
			if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
				return b
			}
		}
	}
	return def
}

func parseOptionalStringSet(args map[string]interface{}, keys ...string) map[string]bool {
	out := map[string]bool{}
	for _, k := range keys {
		raw, ok := args[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case string:
			for _, part := range strings.Split(v, ",") {
				if s := strings.ToLower(strings.TrimSpace(part)); s != "" {
					out[s] = true
				}
			}
		case []any:
			for _, it := range v {
				if s, ok := it.(string); ok {
					if trimmed := strings.ToLower(strings.TrimSpace(s)); trimmed != "" {
						out[trimmed] = true
					}
				}
			}
		case []string:
			for _, s := range v {
				if trimmed := strings.ToLower(strings.TrimSpace(s)); trimmed != "" {
					out[trimmed] = true
				}
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return out
}
