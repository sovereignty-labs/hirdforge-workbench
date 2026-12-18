// P19 (D49): Durable editable follow-up queue REST endpoints and agent tools:
//   - GET    /api/v1/threads/{id}/queue
//   - POST   /api/v1/threads/{id}/queue
//   - PATCH  /api/v1/threads/{id}/queue/{queue_id}
//   - DELETE /api/v1/threads/{id}/queue/{queue_id}
//   - POST   /api/v1/threads/{id}/queue/reorder
//   - POST   /api/v1/threads/{id}/queue/{queue_id}/promote
//
// Agent tools (registered in workbench_tools.go for native + MCP harnesses):
//   - queue_list, queue_read, queue_edit, queue_cancel, queue_reorder, queue_promote_to_steer
package main

import (
	"encoding/json"
	"net/http"
	"strings"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	queueListToolName           = "queue_list"
	queueReadToolName           = "queue_read"
	queueEditToolName           = "queue_edit"
	queueCancelToolName         = "queue_cancel"
	queueReorderToolName        = "queue_reorder"
	queuePromoteToSteerToolName = "queue_promote_to_steer"
)

// --- NBR Phase 2 (Track N6): queue item wire diet ---------------------------
//
// The queue's HTTP surface (REST + queue.updated WS frames) only ever carries
// id / text / mode to consumers: web/src/Composer.tsx renders exactly those
// (item.id keys, item.mode tags, item.text rows) and re-fetches the list after
// every mutation, so thread_id / position / status / created_at / updated_at
// on a queue item are dead wire bytes on these endpoints. Agent tools keep the
// full storepkg.QueuedMessage shape (queue_list/queue_read are the agent's
// source of truth and position/status carry meaning there); only the operator
// REST + WS surface is slimmed.
type queueWireItem struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	Mode string `json:"mode"`
}

func toQueueWireItems(items []storepkg.QueuedMessage) []queueWireItem {
	out := make([]queueWireItem, 0, len(items))
	for _, it := range items {
		out = append(out, queueWireItem{ID: it.ID, Text: it.Text, Mode: it.Mode})
	}
	return out
}

func toQueueWireItem(it storepkg.QueuedMessage) queueWireItem {
	return queueWireItem{ID: it.ID, Text: it.Text, Mode: it.Mode}
}

func (s *Server) emitQueueUpdated(threadID, action string, item *storepkg.QueuedMessage) {
	items := s.store.ListQueuedMessages(threadID, false)
	payload := map[string]any{
		"thread_id": threadID,
		"action":    action,
		"items":     toQueueWireItems(items),
	}
	if item != nil {
		payload["item"] = toQueueWireItem(*item)
	}
	s.emitThreadEvent(threadID, nil, "queue.updated", payload)
	s.event("queue.updated", eventRefs{threadID: threadID}, map[string]any{
		"action": action,
		"count":  len(items),
	})
}

// --- REST handlers ----------------------------------------------------------

func (s *Server) handleListQueue(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	if _, ok := s.store.GetThread(tid); !ok {
		mapAPIError(w, errNotFound("thread "+tid))
		return
	}
	includeAll := strings.EqualFold(r.URL.Query().Get("include_all"), "true") || r.URL.Query().Get("include_all") == "1"
	items := s.store.ListQueuedMessages(tid, includeAll)
	writeJSON(w, http.StatusOK, map[string]any{
		"thread_id": tid,
		"items":     toQueueWireItems(items),
	})
}

type enqueueRequest struct {
	Text string `json:"text"`
	Mode string `json:"mode"`
}

func (s *Server) handleEnqueueMessage(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	th, ok := s.store.GetThread(tid)
	if !ok {
		mapAPIError(w, errNotFound("thread "+tid))
		return
	}
	if th.ArchivedAt != nil {
		mapAPIError(w, errConflict("thread "+tid+" is archived"))
		return
	}
	var req enqueueRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		mapAPIError(w, errInvalid("text is required"))
		return
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = storepkg.QueueModeQueue
	}
	if mode != storepkg.QueueModeQueue && mode != storepkg.QueueModeSteer {
		mapAPIError(w, errInvalid("mode must be 'queue' or 'steer'"))
		return
	}
	qm, err := s.enqueueQueuedMessage(tid, text, mode, s.requestOperatorID(r))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.emitQueueUpdated(tid, "enqueued", &qm)
	if mode == storepkg.QueueModeSteer {
		s.notifyLiveSteer(tid)
	}
	writeJSON(w, http.StatusCreated, toQueueWireItem(qm))
}

type editQueueRequest struct {
	Text string `json:"text"`
}

func (s *Server) handleEditQueueItem(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	qid := r.PathValue("queue_id")
	if _, ok := s.store.GetThread(tid); !ok {
		mapAPIError(w, errNotFound("thread "+tid))
		return
	}
	var req editQueueRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		mapAPIError(w, errInvalid("text is required"))
		return
	}
	qm, err := s.store.EditQueuedMessage(tid, qid, req.Text)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.emitQueueUpdated(tid, "edited", &qm)
	writeJSON(w, http.StatusOK, toQueueWireItem(qm))
}

func (s *Server) handleCancelQueueItem(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	qid := r.PathValue("queue_id")
	if _, ok := s.store.GetThread(tid); !ok {
		mapAPIError(w, errNotFound("thread "+tid))
		return
	}
	qm, err := s.cancelQueuedMessageWithOperator(tid, qid)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.emitQueueUpdated(tid, "cancelled", &qm)
	writeJSON(w, http.StatusOK, toQueueWireItem(qm))
}

type reorderQueueRequest struct {
	ItemIDs []string `json:"item_ids"`
}

func (s *Server) handleReorderQueue(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	if _, ok := s.store.GetThread(tid); !ok {
		mapAPIError(w, errNotFound("thread "+tid))
		return
	}
	var req reorderQueueRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	items, err := s.store.ReorderQueuedMessages(tid, req.ItemIDs)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.emitQueueUpdated(tid, "reordered", nil)
	writeJSON(w, http.StatusOK, map[string]any{
		"thread_id": tid,
		"items":     toQueueWireItems(items),
	})
}

func (s *Server) handlePromoteQueueItem(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	qid := r.PathValue("queue_id")
	if _, ok := s.store.GetThread(tid); !ok {
		mapAPIError(w, errNotFound("thread "+tid))
		return
	}
	qm, err := s.store.PromoteQueuedMessageToSteer(tid, qid)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.takeQueueOrigin(qm.ID) // a steer is consumed mid-turn, never popped into its own session
	// Preserve queueOperators[qm.ID] across promotion so if the turn finishes
	// before consuming the promoted steer, PopNextQueuedMessage retains the
	// submitting operator's identity (cleaned up in consumeSteers if consumed).
	s.emitQueueUpdated(tid, "promoted", &qm)
	s.notifyLiveSteer(tid)
	writeJSON(w, http.StatusOK, toQueueWireItem(qm))
}

// --- Shared privilege guard for queue tools ---------------------------------

func (s *Server) resolveQueueTargetThread(callerThreadID, targetThreadID string, mutating bool) (Thread, error) {
	tid := strings.TrimSpace(targetThreadID)
	if tid == "" {
		tid = callerThreadID
	}
	targetTh, ok := s.store.GetThread(tid)
	if !ok {
		return Thread{}, errNotFound("thread " + tid)
	}
	if mutating && callerThreadID != "" && callerThreadID != tid {
		callerTh, ok := s.store.GetThread(callerThreadID)
		if !ok {
			return Thread{}, errNotFound("caller thread " + callerThreadID)
		}
		if err := checkInteropPrivilege(callerTh, targetTh); err != nil {
			return Thread{}, err
		}
	}
	return targetTh, nil
}

// --- Agent tools (P19 / D49) ------------------------------------------------

type queueListTool struct {
	server   *Server
	threadID string
}

func (t *queueListTool) Name() string { return queueListToolName }
func (t *queueListTool) Description() string {
	return "List durable queued follow-up messages for a thread (omitting threadId targets the calling thread). Optional arguments: threadId, includeAll (boolean, default false)."
}
func (t *queueListTool) Parameters() map[string]string { return map[string]string{} }
func (t *queueListTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	th, err := t.server.resolveQueueTargetThread(t.threadID, parseOptionalString(args, "threadId", "thread_id"), false)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	includeAll := parseOptionalBool(args, false, "includeAll", "include_all")
	items := t.server.store.ListQueuedMessages(th.ID, includeAll)
	return jsonToolOutput(map[string]any{
		"threadId": th.ID,
		"items":    items,
	})
}

type queueReadTool struct {
	server   *Server
	threadID string
}

func (t *queueReadTool) Name() string { return queueReadToolName }
func (t *queueReadTool) Description() string {
	return "Read one durable queued follow-up message by queueId (qm_*). Optional argument: threadId (defaults to calling thread)."
}
func (t *queueReadTool) Parameters() map[string]string {
	return map[string]string{
		"queueId": "Queued message ID (qm_*)",
	}
}
func (t *queueReadTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	th, err := t.server.resolveQueueTargetThread(t.threadID, parseOptionalString(args, "threadId", "thread_id"), false)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	qid := parseOptionalString(args, "queueId", "queue_id", "itemId", "item_id")
	if qid == "" {
		return toolpkg.ToolResult{Error: "queueId is required"}
	}
	qm, ok := t.server.store.GetQueuedMessage(qid)
	if !ok || qm.ThreadID != th.ID {
		return toolpkg.ToolResult{Error: "queued message " + qid + " not found"}
	}
	return jsonToolOutput(qm)
}

type queueEditTool struct {
	server   *Server
	threadID string
}

func (t *queueEditTool) Name() string { return queueEditToolName }
func (t *queueEditTool) Description() string {
	return "Edit the text of a pending queued follow-up message (qm_*). Refuses targeting a thread with broader access_mode or an already-delivered/cancelled item. Optional argument: threadId (defaults to calling thread)."
}
func (t *queueEditTool) Parameters() map[string]string {
	return map[string]string{
		"queueId": "Pending queued message ID (qm_*)",
		"text":    "Replacement prompt text",
	}
}
func (t *queueEditTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	th, err := t.server.resolveQueueTargetThread(t.threadID, parseOptionalString(args, "threadId", "thread_id"), true)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	qid := parseOptionalString(args, "queueId", "queue_id", "itemId", "item_id")
	text := parseOptionalString(args, "text", "message")
	if qid == "" || text == "" {
		return toolpkg.ToolResult{Error: "queueId and text are required"}
	}
	qm, err := t.server.store.EditQueuedMessage(th.ID, qid, text)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	t.server.emitQueueUpdated(th.ID, "edited", &qm)
	return jsonToolOutput(qm)
}

type queueCancelTool struct {
	server   *Server
	threadID string
}

func (t *queueCancelTool) Name() string { return queueCancelToolName }
func (t *queueCancelTool) Description() string {
	return "Cancel a pending queued follow-up message (qm_*). Refuses targeting a thread with broader access_mode or an already-delivered item. Optional argument: threadId (defaults to calling thread)."
}
func (t *queueCancelTool) Parameters() map[string]string {
	return map[string]string{
		"queueId": "Pending queued message ID (qm_*)",
	}
}
func (t *queueCancelTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	th, err := t.server.resolveQueueTargetThread(t.threadID, parseOptionalString(args, "threadId", "thread_id"), true)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	qid := parseOptionalString(args, "queueId", "queue_id", "itemId", "item_id")
	if qid == "" {
		return toolpkg.ToolResult{Error: "queueId is required"}
	}
	qm, err := t.server.cancelQueuedMessageWithOperator(th.ID, qid)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	t.server.emitQueueUpdated(th.ID, "cancelled", &qm)
	return jsonToolOutput(qm)
}

type queueReorderTool struct {
	server   *Server
	threadID string
}

func (t *queueReorderTool) Name() string { return queueReorderToolName }
func (t *queueReorderTool) Description() string {
	return "Reorder pending queued follow-up messages for a thread. Pass itemIds as an array of pending queue IDs (qm_*) in desired execution order. Optional argument: threadId (defaults to calling thread)."
}
func (t *queueReorderTool) Parameters() map[string]string {
	return map[string]string{
		"itemIds": "Ordered JSON array of pending queue IDs (qm_*)",
	}
}
func (t *queueReorderTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	th, err := t.server.resolveQueueTargetThread(t.threadID, parseOptionalString(args, "threadId", "thread_id"), true)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	ids, err := parseStringSliceArg(args, "itemIds", "item_ids")
	if err != nil || len(ids) == 0 {
		return toolpkg.ToolResult{Error: "itemIds must be a non-empty array of queued message IDs"}
	}
	items, err := t.server.store.ReorderQueuedMessages(th.ID, ids)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	t.server.emitQueueUpdated(th.ID, "reordered", nil)
	return jsonToolOutput(map[string]any{
		"threadId": th.ID,
		"items":    items,
	})
}

type queuePromoteToSteerTool struct {
	server   *Server
	threadID string
}

func (t *queuePromoteToSteerTool) Name() string { return queuePromoteToSteerToolName }
func (t *queuePromoteToSteerTool) Description() string {
	return "Promote a pending queued follow-up message (mode='queue') to mode='steer' so the running turn injects it before its next model call. Optional argument: threadId (defaults to calling thread)."
}
func (t *queuePromoteToSteerTool) Parameters() map[string]string {
	return map[string]string{
		"queueId": "Pending queued message ID (qm_*)",
	}
}
func (t *queuePromoteToSteerTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	th, err := t.server.resolveQueueTargetThread(t.threadID, parseOptionalString(args, "threadId", "thread_id"), true)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	qid := parseOptionalString(args, "queueId", "queue_id", "itemId", "item_id")
	if qid == "" {
		return toolpkg.ToolResult{Error: "queueId is required"}
	}
	qm, err := t.server.store.PromoteQueuedMessageToSteer(th.ID, qid)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	t.server.takeQueueOrigin(qm.ID)
	t.server.emitQueueUpdated(th.ID, "promoted", &qm)
	t.server.notifyLiveSteer(th.ID)
	return jsonToolOutput(qm)
}

func parseStringSliceArg(args map[string]any, keys ...string) ([]string, error) {
	for _, k := range keys {
		raw, ok := args[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case []string:
			return v, nil
		case []any:
			out := make([]string, 0, len(v))
			for _, it := range v {
				s, ok := it.(string)
				if !ok {
					return nil, errInvalid(k + " elements must be strings")
				}
				if tr := strings.TrimSpace(s); tr != "" {
					out = append(out, tr)
				}
			}
			return out, nil
		case string:
			trimmed := strings.TrimSpace(v)
			if strings.HasPrefix(trimmed, "[") {
				var out []string
				if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
					return nil, errInvalid(k + " invalid JSON array: " + err.Error())
				}
				return out, nil
			}
			parts := strings.Split(trimmed, ",")
			out := make([]string, 0, len(parts))
			for _, p := range parts {
				if tr := strings.TrimSpace(p); tr != "" {
					out = append(out, tr)
				}
			}
			return out, nil
		}
	}
	return nil, nil
}
