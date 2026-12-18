// Tomte management tools (agent-facing):
//
//   - tomte_list    (depth-0 and child, read-only)
//   - tomte_get     (depth-0 and child, read-only)
//   - tomte_create  (depth-0 only)
//   - tomte_update  (depth-0 only)
//   - tomte_pause   (depth-0 only)
//   - tomte_wake    (depth-0 only)
//   - tomte_run     (depth-0 only)
//   - tomte_delete  (depth-0 only)
//
// Registered once in registerWorkbenchTools, so the native harness and every
// ACP plugin harness (through the loopback MCP bridge) see the same eight
// tools. Every mutating tool calls the SAME server method the HTTP handler
// calls (createTomte / updateTomte / setTomtePaused / runTomte / deleteTomte),
// so validation, tomteWriteMu serialisation and event logging exist once.
//
// Doctrine (D36.5): creating, editing, running or deleting a standing agent is
// an effect outside the calling thread's worktree, so each mutating tool is a
// held step in managed/standard mode (policy.go). In unmanaged mode they are
// free for an ordinary Projects/Chat thread — but a Tomte's own session is
// always held (applyTomteScope, tomte.manage.self_scope): a Tomte can never
// silently spawn a peer, rewrite its own soul, raise its own autonomy or touch
// another Tomte, trusted included.
//
// The endpoint listing deliberately carries only {id, name}: auth_ref and base
// URLs never reach a model's context.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	tomteListToolName   = "tomte_list"
	tomteGetToolName    = "tomte_get"
	tomteCreateToolName = "tomte_create"
	tomteUpdateToolName = "tomte_update"
	tomtePauseToolName  = "tomte_pause"
	tomteWakeToolName   = "tomte_wake"
	tomteRunToolName    = "tomte_run"
	tomteDeleteToolName = "tomte_delete"
)

// tomteMutatingToolNames are the six tools that change a Tomte or start one.
// policy.go classifies them held (managed/standard) and the Tomte scope holds
// them even for a trusted Tomte.
var tomteMutatingToolNames = map[string]bool{
	tomteCreateToolName: true, tomteUpdateToolName: true, tomteDeleteToolName: true,
	tomtePauseToolName: true, tomteWakeToolName: true, tomteRunToolName: true,
}

// tomteHarnessProbeWait bounds the harness availability probe in tomte_list.
const tomteHarnessProbeWait = 5 * time.Second

// tomteIDKeys are the accepted spellings of the Tomte id argument.
var tomteIDKeys = []string{"tomte_id", "tomteId", "id"}

// tomteIDFromArgs is the Tomte id a call names, for policy reasons ("" when absent).
func tomteIDFromArgs(args map[string]any) string {
	return parseOptionalString(args, tomteIDKeys...)
}

// tomteCreateReason summarises a tomte_create call for the approval card.
func tomteCreateReason(args map[string]any) string {
	level := parseOptionalString(args, "autonomy_level", "autonomyLevel")
	if level == "" {
		level = storepkg.TomteAutonomyAskFirst
	}
	reason := fmt.Sprintf("create tomte %q (autonomy=%s)", parseOptionalString(args, "name"), level)
	if role := parseOptionalString(args, "role"); role != "" {
		reason += ", role: " + tomteExcerpt(role, 120)
	}
	return reason
}

// tomteUpdateReason summarises a tomte_update call for the approval card,
// naming the high-impact fields it changes so the operator need not expand args.
func tomteUpdateReason(args map[string]any) string {
	var changes []string
	if v := parseOptionalString(args, "autonomy_level", "autonomyLevel"); v != "" {
		changes = append(changes, "autonomy_level="+v)
	}
	if v := parseOptionalString(args, "harness"); v != "" {
		changes = append(changes, "harness="+v)
	}
	if _, ok := toolArg(args, "soul_md", "soulMd"); ok {
		changes = append(changes, "soul_md updated")
	}
	if _, ok := toolArg(args, "project_ids", "projectIds"); ok {
		changes = append(changes, "project_ids updated")
	}
	if v, ok := args["schedule"]; ok {
		if v == nil {
			changes = append(changes, "schedule removed")
		} else {
			changes = append(changes, "schedule updated")
		}
	}
	reason := "update tomte " + tomteIDFromArgs(args)
	if len(changes) > 0 {
		reason += " (" + strings.Join(changes, ", ") + ")"
	}
	return reason
}

func tomteURLHash(id string) string { return "#tomte/" + id }

func toolCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// --- argument parsing ------------------------------------------------------------

// toolArg returns the first present (non-absent) key's value. A key whose value
// is JSON null counts as present with a nil value.
func toolArg(args map[string]any, keys ...string) (any, bool) {
	for _, k := range keys {
		if v, ok := args[k]; ok {
			return v, true
		}
	}
	return nil, false
}

// toolStringPtr reads an optional string field. Absent or null → nil.
func toolStringPtr(args map[string]any, field string, keys ...string) (*string, error) {
	v, ok := toolArg(args, keys...)
	if !ok || v == nil {
		return nil, nil
	}
	s, ok := v.(string)
	if !ok {
		return nil, errInvalid(fmt.Sprintf("%s must be a string", field))
	}
	return &s, nil
}

func toolBoolPtr(args map[string]any, field string, keys ...string) (*bool, error) {
	v, ok := toolArg(args, keys...)
	if !ok || v == nil {
		return nil, nil
	}
	switch b := v.(type) {
	case bool:
		return &b, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(b)) {
		case "true":
			t := true
			return &t, nil
		case "false":
			f := false
			return &f, nil
		}
	}
	return nil, errInvalid(field + " must be a boolean")
}

// toolStringList accepts []any / []string / a comma-separated string (or a
// JSON-array string) of ids. An empty string is an empty list.
func toolStringList(args map[string]any, field string, keys ...string) (*[]string, error) {
	v, ok := toolArg(args, keys...)
	if !ok || v == nil {
		return nil, nil
	}
	out := []string{}
	switch list := v.(type) {
	case string:
		raw := strings.TrimSpace(list)
		if strings.HasPrefix(raw, "[") {
			var arr []string
			if err := json.Unmarshal([]byte(raw), &arr); err != nil {
				return nil, errInvalid(field + " must be an array of strings: " + err.Error())
			}
			out = append(out, arr...)
		} else if raw != "" {
			for _, part := range strings.Split(raw, ",") {
				out = append(out, strings.TrimSpace(part))
			}
		}
	case []string:
		out = append(out, list...)
	case []any:
		for _, it := range list {
			s, ok := it.(string)
			if !ok {
				return nil, errInvalid(field + " must contain only strings")
			}
			out = append(out, s)
		}
	default:
		return nil, errInvalid(field + " must be an array of strings or a comma-separated string")
	}
	return &out, nil
}

// tomteScheduleKeys maps every accepted schedule key spelling to the snake_case
// wire key tomteScheduleInput decodes.
var tomteScheduleKeys = map[string]string{
	"type": "type", "every_ms": "every_ms", "everyMs": "every_ms",
	"time_of_day": "time_of_day", "timeOfDay": "time_of_day",
	"times_of_day": "times_of_day", "timesOfDay": "times_of_day",
	"weekdays": "weekdays", "enabled": "enabled",
}

// toolSchedule reads the schedule argument. The returned raw message is empty
// when the argument is absent, "null" to clear, or the normalised snake_case
// object. Unknown keys are refused.
func toolSchedule(args map[string]any) (json.RawMessage, error) {
	v, ok := args["schedule"]
	if !ok {
		return nil, nil
	}
	if v == nil {
		return json.RawMessage("null"), nil
	}
	if str, isStr := v.(string); isStr {
		raw := strings.TrimSpace(str)
		switch raw {
		case "":
			return nil, nil
		case "null":
			return json.RawMessage("null"), nil
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, errInvalid("schedule must be an object or a JSON object string: " + err.Error())
		}
		v = m
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errInvalid("schedule must be an object (or JSON object string), or null to clear it")
	}
	norm := make(map[string]any, len(m))
	for k, val := range m {
		canon, known := tomteScheduleKeys[k]
		if !known {
			return nil, errInvalid("unknown schedule key " + k + " (allowed: type, every_ms, time_of_day, times_of_day, weekdays, enabled)")
		}
		if _, dup := norm[canon]; dup {
			return nil, errInvalid("schedule key " + canon + " given twice")
		}
		norm[canon] = val
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return nil, errInvalid("schedule: " + err.Error())
	}
	return b, nil
}

// tomteWriteRequestFromArgs maps tool arguments onto tomteWriteRequest, setting
// a pointer only for keys actually present so an update never wipes an omitted
// field.
func tomteWriteRequestFromArgs(args map[string]any, s *Server, callerThreadID string) (tomteWriteRequest, error) {
	var req tomteWriteRequest
	var err error
	if req.Name, err = toolStringPtr(args, "name", "name"); err != nil {
		return req, err
	}
	if req.Role, err = toolStringPtr(args, "role", "role"); err != nil {
		return req, err
	}
	if req.SoulMD, err = toolStringPtr(args, "soul_md", "soul_md", "soulMd"); err != nil {
		return req, err
	}
	if req.ProjectIDs, err = toolStringList(args, "project_ids", "project_ids", "projectIds"); err != nil {
		return req, err
	}
	if req.Harness, err = toolStringPtr(args, "harness", "harness"); err != nil {
		return req, err
	}
	if req.EndpointID, err = toolStringPtr(args, "endpoint_id", "endpoint_id", "endpointId", "endpoint"); err != nil {
		return req, err
	}
	if req.EndpointID == nil {
		// An explicit null clears the endpoint, like "" (and like schedule: null).
		if v, present := toolArg(args, "endpoint_id", "endpointId", "endpoint"); present && v == nil {
			empty := ""
			req.EndpointID = &empty
		}
	}
	if req.Model, err = toolStringPtr(args, "model", "model"); err != nil {
		return req, err
	}
	if req.Voice, err = toolStringPtr(args, "voice", "voice"); err != nil {
		return req, err
	}
	if req.AutonomyLevel, err = toolStringPtr(args, "autonomy_level", "autonomy_level", "autonomyLevel"); err != nil {
		return req, err
	}
	if req.AutonomyLevel != nil {
		if err := s.checkTomteAutonomyEscalation(callerThreadID, *req.AutonomyLevel); err != nil {
			return req, err
		}
	}
	if req.LoopPreset, err = toolStringPtr(args, "loop_preset", "loop_preset", "loopPreset"); err != nil {
		return req, err
	}
	if req.Paused, err = toolBoolPtr(args, "paused", "paused"); err != nil {
		return req, err
	}
	if req.Schedule, err = toolSchedule(args); err != nil {
		return req, err
	}
	return req, nil
}

// checkTomteAutonomyEscalation caps what a caller may write into a Tomte's
// autonomy level: a caller may never raise a Tomte above the access level it
// itself runs with, so a managed (ask_first) or standard (chores) thread can
// never mint or promote a trusted Tomte. HTTP operator requests pass an empty
// caller thread id and stay unconstrained.
func (s *Server) checkTomteAutonomyEscalation(callerThreadID, level string) error {
	callerMode, err := tomteAutonomyToAccessMode(level)
	if err != nil {
		return err // also rejects unknown levels with the usual 400
	}
	if callerThreadID == "" {
		return nil // HTTP / non-agent caller: operator authority, unconstrained
	}
	th, ok := s.store.GetThread(callerThreadID)
	if !ok {
		return errInvalid("caller thread not found; cannot verify autonomy escalation")
	}
	if accessModeRank(th.AccessMode) == 0 {
		return errInvalid("caller thread has an unknown access mode; cannot verify autonomy escalation")
	}
	if accessModeRank(callerMode) > accessModeRank(th.AccessMode) {
		return errInvalid(fmt.Sprintf("autonomy escalation refused: this thread runs as %q; may not set autonomy_level=%q (needs %q or lower)",
			th.AccessMode, level, callerMode))
	}
	return nil
}

func tomteIDArg(args map[string]any) (string, error) {
	id := parseOptionalString(args, tomteIDKeys...)
	if id == "" {
		return "", errInvalid("tomte_id is required (call tomte_list to see ids)")
	}
	return id, nil
}

// tomteOptionalFields documents the create/update fields shared by both tools.
func tomteOptionalFields() map[string]string {
	return map[string]string{
		"soul_md":        "Standing Markdown instructions, persona, communication style, playbooks, and boundaries (up to 64 KiB).",
		"project_ids":    "Array (or comma-separated string) of open project IDs to assign (call project_list first; omit for scratch-only).",
		"harness":        "Harness ID (default 'native'; or an available plugin harness from tomte_list).",
		"endpoint_id":    "Configured inference endpoint ID or unique endpoint name (from tomte_list available_endpoints).",
		"model":          "Model ID to run on the chosen harness/endpoint (e.g. 'cyber1', 'qwen').",
		"voice":          "Optional speech voice preference (single line, <= 64 chars, e.g. 'tara'); '' uses the voice service's default.",
		"autonomy_level": "One of 'ask_first' (default, managed), 'chores' (standard), or 'trusted' (unmanaged; never bypasses policy/opsd).",
		"loop_preset":    "Optional loop preset: '', 'verify-fix', 'audit', 'implement-review-fix', or custom tag.",
		"paused":         "Boolean (default false). Set true to create paused/asleep.",
		"schedule":       "Optional schedule object (or JSON string): {type:'interval', every_ms:>=60000, enabled?:bool} or {type:'fixed_time', time_of_day:'HH:MM', times_of_day?:['HH:MM',...], weekdays?:[0..6], enabled?:bool}. times_of_day allows up to 12 daily times; time_of_day stays the first sorted time. Accepts snake_case or camelCase keys.",
	}
}

// --- tomte_list ------------------------------------------------------------------

type tomteListTool struct{ server *Server }

func (t *tomteListTool) Name() string { return tomteListToolName }

func (t *tomteListTool) Description() string {
	return "List every standing Tomte (id, name, role, mood, evidence_chip, autonomy_level, harness, endpoint_id, model, project_ids, schedule_summary, paused, thread_id, pending_holds, pending_questions, last_run_at) PLUS available_endpoints ({id, name} of live inference endpoints) and available_harnesses ({id, label, available}) so you can discover valid choices before tomte_create. Use project_list to discover project_ids."
}

func (t *tomteListTool) Parameters() map[string]string         { return map[string]string{} }
func (t *tomteListTool) OptionalParameters() map[string]string { return map[string]string{} }

// tomteListEntry is the compact per-Tomte row of tomte_list: no soul_md (up to
// 64 KiB each) — tomte_get returns the full record.
type tomteListEntry struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Role             string   `json:"role"`
	Mood             string   `json:"mood"`
	EvidenceChip     string   `json:"evidence_chip"`
	AutonomyLevel    string   `json:"autonomy_level"`
	Harness          string   `json:"harness"`
	EndpointID       *string  `json:"endpoint_id"`
	Model            string   `json:"model"`
	ProjectIDs       []string `json:"project_ids"`
	ScheduleSummary  *string  `json:"schedule_summary"`
	Paused           bool     `json:"paused"`
	ThreadID         string   `json:"thread_id"`
	PendingHolds     int      `json:"pending_holds"`
	PendingQuestions int      `json:"pending_questions"`
	LastRunAt        *string  `json:"last_run_at"`
	URLHash          string   `json:"url_hash"`
}

type tomteEndpointChoice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type tomteHarnessChoice struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Available bool   `json:"available"`
	Error     string `json:"error,omitempty"`
}

// tomteAvailableEndpoints lists the live endpoints as {id, name} only — never
// auth_ref, base_url or any key material.
func (s *Server) tomteAvailableEndpoints() []tomteEndpointChoice {
	out := []tomteEndpointChoice{}
	for _, ep := range s.store.ListEndpoints() {
		if ep.ArchivedAt != nil {
			continue
		}
		out = append(out, tomteEndpointChoice{ID: ep.ID, Name: ep.Name})
	}
	return out
}

// tomteAvailableHarnesses probes every installed harness (parallel, bounded) so
// the agent sees which ones can actually run. A probe error is reported on the
// row, not hidden.
func (s *Server) tomteAvailableHarnesses(ctx context.Context) []tomteHarnessChoice {
	ids := make([]string, 0, len(s.harnesses))
	for id := range s.harnesses {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	ctx, cancel := context.WithTimeout(ctx, tomteHarnessProbeWait)
	defer cancel()
	out := make([]tomteHarnessChoice, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(i int, h harness.Harness) {
			defer wg.Done()
			info, err := h.Probe(ctx)
			row := tomteHarnessChoice{ID: h.ID(), Label: info.Name}
			switch {
			case err != nil:
				row.Error = err.Error()
			case info.Status == harness.StatusReady:
				row.Available = true
			default:
				row.Error = info.Status
				if info.Error != "" {
					row.Error = info.Error
				}
			}
			if row.Label == "" {
				row.Label = h.ID()
			}
			out[i] = row
		}(i, s.harnesses[id])
	}
	wg.Wait()
	sort.SliceStable(out, func(a, b int) bool { return out[a].ID == harness.NativeID && out[b].ID != harness.NativeID })
	return out
}

func (t *tomteListTool) Execute(args map[string]any) toolpkg.ToolResult {
	all := t.server.store.ListTomtes()
	entries := make([]tomteListEntry, 0, len(all))
	for _, tm := range all {
		v := t.server.tomteViewOf(tm)
		entries = append(entries, tomteListEntry{
			ID: v.ID, Name: v.Name, Role: v.Role, Mood: v.Mood, EvidenceChip: v.EvidenceChip,
			AutonomyLevel: v.AutonomyLevel, Harness: v.Harness, EndpointID: v.EndpointID, Model: v.Model,
			ProjectIDs: v.ProjectIDs, ScheduleSummary: v.ScheduleSummary, Paused: v.Paused, ThreadID: v.ThreadID,
			PendingHolds: v.PendingHolds, PendingQuestions: v.PendingQuestions, LastRunAt: v.LastRunAt,
			URLHash: tomteURLHash(v.ID),
		})
	}
	return jsonToolOutput(map[string]any{
		"tomtes":              entries,
		"available_endpoints": t.server.tomteAvailableEndpoints(),
		"available_harnesses": t.server.tomteAvailableHarnesses(context.Background()),
	})
}

// --- tomte_get -------------------------------------------------------------------

type tomteGetTool struct{ server *Server }

func (t *tomteGetTool) Name() string { return tomteGetToolName }

func (t *tomteGetTool) Description() string {
	return "Read one Tomte in full: its record (including soul_md), pending held steps, pending questions and recent journal, plus url_hash for the operator-facing link."
}

func (t *tomteGetTool) Parameters() map[string]string {
	return map[string]string{"tomte_id": "Tomte id (e.g. tomte_1_ab12cd34; see tomte_list)"}
}

func (t *tomteGetTool) Execute(args map[string]any) toolpkg.ToolResult {
	id, err := tomteIDArg(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	detail, err := t.server.getTomteDetail(id)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"tomte": detail.Tomte, "held": detail.Held, "questions": detail.Questions,
		"secret_requests": detail.SecretRequests, "journal": detail.Journal,
		"url_hash": tomteURLHash(detail.Tomte.ID),
	})
}

// --- tomte_create ----------------------------------------------------------------

type tomteCreateTool struct {
	server *Server
	ctx    context.Context
	// threadID is the calling thread: the no-escalation cap keys off its
	// access mode. Empty (HTTP / tests) leaves autonomy unconstrained.
	threadID string
}

func (t *tomteCreateTool) Name() string { return tomteCreateToolName }

func (t *tomteCreateTool) Description() string {
	return "Create a standing Tomte: a named, role-based agent with its own backing thread, optional soul (standing instructions), project assignment, harness/endpoint/model, autonomy level and recurring schedule. Call tomte_list first to see valid endpoints/harnesses and project_list for project_ids. Requires operator approval unless this thread is unmanaged. Returns the new Tomte and a url_hash link."
}

func (t *tomteCreateTool) Parameters() map[string]string {
	return map[string]string{
		"name": "Display name of the Tomte (single line, <= 80 chars, e.g. 'Chuck Norse').",
		"role": "Short role description (single line, <= 120 chars).",
	}
}

func (t *tomteCreateTool) OptionalParameters() map[string]string { return tomteOptionalFields() }

func (t *tomteCreateTool) Execute(args map[string]any) toolpkg.ToolResult {
	req, err := tomteWriteRequestFromArgs(args, t.server, t.threadID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	created, err := t.server.createTomte(toolCtx(t.ctx), req)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{"tomte": t.server.tomteViewOf(created), "url_hash": tomteURLHash(created.ID)})
}

// --- tomte_update ----------------------------------------------------------------

type tomteUpdateTool struct {
	server *Server
	ctx    context.Context
	// threadID is the calling thread: the no-escalation cap keys off its
	// access mode. Empty (HTTP / tests) leaves autonomy unconstrained.
	threadID string
}

func (t *tomteUpdateTool) Name() string { return tomteUpdateToolName }

func (t *tomteUpdateTool) Description() string {
	return "Partially update a Tomte: only the fields you pass change; omitted fields are left alone. Pass schedule: null to remove its schedule. Changing soul_md, role or autonomy_level resets the harness session so the next round starts fresh. Requires operator approval unless this thread is unmanaged."
}

func (t *tomteUpdateTool) Parameters() map[string]string {
	return map[string]string{"tomte_id": "Tomte id to update"}
}

func (t *tomteUpdateTool) OptionalParameters() map[string]string {
	m := tomteOptionalFields()
	m["name"] = "New display name (single line, <= 80 chars)."
	m["role"] = "New role description (single line, <= 120 chars)."
	m["endpoint_id"] = "Inference endpoint ID or unique endpoint name to switch to; null or \"\" clears the endpoint. Omit to leave it unchanged."
	m["schedule"] = "Schedule object (or JSON string) to set/replace — {type:'interval', every_ms:>=60000, enabled?:bool} or {type:'fixed_time', time_of_day:'HH:MM', times_of_day?:['HH:MM',...], weekdays?:[0..6], enabled?:bool} — or null to remove the schedule. Omit to leave it unchanged."
	return m
}

func (t *tomteUpdateTool) Execute(args map[string]any) toolpkg.ToolResult {
	id, err := tomteIDArg(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	req, err := tomteWriteRequestFromArgs(args, t.server, t.threadID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if req.Name == nil && req.Role == nil && req.SoulMD == nil && req.ProjectIDs == nil && req.Harness == nil &&
		req.EndpointID == nil && req.Model == nil && req.Voice == nil && req.AutonomyLevel == nil && req.LoopPreset == nil &&
		req.Paused == nil && len(req.Schedule) == 0 {
		return toolpkg.ToolResult{Error: "nothing to update: pass at least one field besides tomte_id"}
	}
	updated, err := t.server.updateTomte(toolCtx(t.ctx), id, req)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{"tomte": t.server.tomteViewOf(updated), "url_hash": tomteURLHash(updated.ID)})
}

// --- tomte_pause / tomte_wake ----------------------------------------------------

type tomtePauseWakeTool struct {
	server *Server
	ctx    context.Context
	pause  bool
}

func (t *tomtePauseWakeTool) Name() string {
	if t.pause {
		return tomtePauseToolName
	}
	return tomteWakeToolName
}

func (t *tomtePauseWakeTool) Description() string {
	if t.pause {
		return "Pause (put to sleep) a Tomte: its schedule stops firing and manual runs are refused until it is woken. Requires operator approval unless this thread is unmanaged."
	}
	return "Wake a paused Tomte: its schedule resumes and it can be run again. Requires operator approval unless this thread is unmanaged."
}

func (t *tomtePauseWakeTool) Parameters() map[string]string {
	if t.pause {
		return map[string]string{"tomte_id": "Tomte id to pause"}
	}
	return map[string]string{"tomte_id": "Tomte id to wake"}
}

func (t *tomtePauseWakeTool) Execute(args map[string]any) toolpkg.ToolResult {
	id, err := tomteIDArg(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	saved, err := t.server.setTomtePaused(toolCtx(t.ctx), id, t.pause)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{"tomte": t.server.tomteViewOf(saved)})
}

// --- tomte_run -------------------------------------------------------------------

type tomteRunTool struct {
	server *Server
	ctx    context.Context
}

func (t *tomteRunTool) Name() string { return tomteRunToolName }

func (t *tomteRunTool) Description() string {
	return "Start one round on a Tomte now (asynchronous: returns the session_id immediately; the round runs on the Tomte's own thread). Refused while the Tomte is paused or already running. Requires operator approval unless this thread is unmanaged."
}

func (t *tomteRunTool) Parameters() map[string]string {
	return map[string]string{"tomte_id": "Tomte id to run a round now"}
}

func (t *tomteRunTool) OptionalParameters() map[string]string {
	return map[string]string{"prompt": "Optional prompt override for this round (defaults to the Tomte's standard round prompt)"}
}

func (t *tomteRunTool) Execute(args map[string]any) toolpkg.ToolResult {
	id, err := tomteIDArg(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	tm, ses, err := t.server.runTomte(toolCtx(t.ctx), id, parseOptionalString(args, "prompt"))
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{"tomte": t.server.tomteViewOf(tm), "session_id": ses.ID, "url_hash": tomteURLHash(tm.ID)})
}

// --- tomte_delete ----------------------------------------------------------------

type tomteDeleteTool struct {
	server   *Server
	threadID string // the calling thread
	ctx      context.Context
}

func (t *tomteDeleteTool) Name() string { return tomteDeleteToolName }

func (t *tomteDeleteTool) Description() string {
	return "Delete a Tomte: stops and archives its backing thread and removes its schedule. Irreversible. A Tomte cannot delete itself from its own thread. Requires operator approval unless this thread is unmanaged."
}

func (t *tomteDeleteTool) Parameters() map[string]string {
	return map[string]string{"tomte_id": "Tomte id to delete (stops & archives its backing thread and removes its schedule)"}
}

func (t *tomteDeleteTool) Execute(args map[string]any) toolpkg.ToolResult {
	id, err := tomteIDArg(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	// Deleting stops the target's session and waits for it to settle; from the
	// Tomte's own thread that is this very call, so it could only time out.
	if tm, ok := t.server.store.GetTomte(id); ok && t.threadID != "" && tm.ThreadID == t.threadID {
		return toolpkg.ToolResult{Error: "a tomte cannot delete itself from its own thread: ask the operator, or delete it from another conversation"}
	}
	if err := t.server.deleteTomte(toolCtx(t.ctx), id); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{"deleted": true, "tomte_id": id})
}

// --- Tomte skills library tools -------------------------------------------------------
//
// The skills library (tomte_skills.go, v24 store migration) is the standing
// Markdown every Tomte's prompt draws from. tomte_skill_list is read-only
// (depth-0 and child); create/update/delete are depth-0 only and call the SAME
// store methods the HTTP handlers call. policy.go classifies them like their
// tomte_* counterparts, and applyTomteScope holds all three even for a trusted
// Tomte (the library is shared by every Tomte).
const (
	tomteSkillListToolName   = "tomte_skill_list"
	tomteSkillCreateToolName = "tomte_skill_create"
	tomteSkillUpdateToolName = "tomte_skill_update"
	tomteSkillDeleteToolName = "tomte_skill_delete"
)

// tomteSkillMutatingToolNames are the three tools that change the skills
// library; applyTomteScope holds them even for a trusted Tomte.
var tomteSkillMutatingToolNames = map[string]bool{
	tomteSkillCreateToolName: true,
	tomteSkillUpdateToolName: true,
	tomteSkillDeleteToolName: true,
}

// skillIDArg reads the skill id a call names, accepting the usual spellings.
func skillIDArg(args map[string]any) (string, error) {
	id := parseOptionalString(args, "skill_id", "skillId", "id")
	if id == "" {
		return "", errInvalid("skill_id is required (call tomte_skill_list to see ids)")
	}
	return id, nil
}

func skillIDFromArgsOrEmpty(args map[string]any) string {
	return parseOptionalString(args, "skill_id", "skillId", "id")
}

// skillFields documents the fields shared by create/update.
func skillFields() map[string]string {
	return map[string]string{
		"name":        "Skill name (single line, <= 80 chars, e.g. 'PR Hygiene Check').",
		"description": "One-line summary (<= 240 chars) shown above the body.",
		"body_md":     "Markdown instructions injected into every applicable turn (<= 32 KiB).",
		"tomte_ids":   "Array (or comma-separated string) of Tomte ids to scope this skill to; empty/omitted means shared across ALL Tomtes.",
		"enabled":     "Boolean (default true). A disabled skill is stored but never injected.",
	}
}

// --- tomte_skill_list ------------------------------------------------------------

type tomteSkillListTool struct{ server *Server }

func (t *tomteSkillListTool) Name() string { return tomteSkillListToolName }

func (t *tomteSkillListTool) Description() string {
	return "List every Tomte skill (id, name, description, body_md, tomte_ids, enabled, created_at, updated_at). Skills with an empty tomte_ids are shared across ALL Tomtes; others apply only to the Tomte ids they name. Optional tomte_id filter returns only skills applicable to that Tomte (shared + scoped). Read-only."
}

func (t *tomteSkillListTool) Parameters() map[string]string { return map[string]string{} }

func (t *tomteSkillListTool) OptionalParameters() map[string]string {
	return map[string]string{"tomte_id": "Optional Tomte id filter (returns shared + skills scoped to that Tomte)"}
}

func (t *tomteSkillListTool) Execute(args map[string]any) toolpkg.ToolResult {
	all := t.server.store.ListTomteSkills()
	filter := parseOptionalString(args, "tomte_id", "tomteId")
	views := make([]tomteSkillResponse, 0, len(all))
	for _, sk := range all {
		if filter != "" && !storepkg.SkillMatchesTomte(sk, filter) {
			continue
		}
		views = append(views, tomteSkillToResponse(sk))
	}
	return jsonToolOutput(map[string]any{"skills": views})
}

// --- tomte_skill_create -------------------------------------------------------------

type tomteSkillCreateTool struct {
	server *Server
	ctx    context.Context
}

func (t *tomteSkillCreateTool) Name() string { return tomteSkillCreateToolName }

func (t *tomteSkillCreateTool) Description() string {
	return "Create a Tomte skill: standing Markdown instructions injected into every applicable Tomte turn's standing prompt. An empty tomte_ids list makes it shared across ALL Tomtes; a non-empty list scopes it to those Tomte ids. Requires operator approval unless this thread is unmanaged. Returns the created skill."
}

func (t *tomteSkillCreateTool) Parameters() map[string]string {
	return map[string]string{"name": "Skill name (single line, <= 80 chars)."}
}

func (t *tomteSkillCreateTool) OptionalParameters() map[string]string { return skillFields() }

func (t *tomteSkillCreateTool) Execute(args map[string]any) toolpkg.ToolResult {
	req, err := skillWriteRequestFromArgs(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if req.Name == nil {
		return toolpkg.ToolResult{Error: "name is required"}
	}
	sk, err := t.server.buildTomteSkill(*req.Name, req.Description, req.BodyMD, req.TomteIDs, req.Enabled, false)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	created, err := t.server.store.CreateTomteSkill(sk)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{"skill": tomteSkillToResponse(created)})
}

// --- tomte_skill_update ---------------------------------------------------------------

type tomteSkillUpdateTool struct {
	server *Server
	ctx    context.Context
}

func (t *tomteSkillUpdateTool) Name() string { return tomteSkillUpdateToolName }

func (t *tomteSkillUpdateTool) Description() string {
	return "Partially update a Tomte skill: only the fields you pass change. Changing the scope (tomte_ids) changes which Tomtes it is injected into; enabled=false stores it without injecting. Requires operator approval unless this thread is unmanaged."
}

func (t *tomteSkillUpdateTool) Parameters() map[string]string {
	return map[string]string{"skill_id": "Skill id to update (see tomte_skill_list)"}
}

func (t *tomteSkillUpdateTool) OptionalParameters() map[string]string { return skillFields() }

func (t *tomteSkillUpdateTool) Execute(args map[string]any) toolpkg.ToolResult {
	id, err := skillIDArg(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	cur, ok := t.server.store.GetTomteSkill(id)
	if !ok {
		return toolpkg.ToolResult{Error: errNotFound("tomte skill " + id).Error()}
	}
	req, err := skillWriteRequestFromArgs(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if req.Name == nil && req.Description == nil && req.BodyMD == nil && req.TomteIDs == nil && req.Enabled == nil {
		return toolpkg.ToolResult{Error: "nothing to update: pass at least one field besides skill_id"}
	}
	next := cur
	if req.Name != nil {
		next.Name = *req.Name
	}
	if req.Description != nil {
		next.Description = *req.Description
	}
	if req.BodyMD != nil {
		next.BodyMD = *req.BodyMD
	}
	if req.TomteIDs != nil {
		next.TomteIDs = *req.TomteIDs
	}
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}
	next.ID = id
	validated, err := t.server.validateTomteSkill(next)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	updated, err := t.server.store.UpdateTomteSkill(validated)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{"skill": tomteSkillToResponse(updated)})
}

// --- tomte_skill_delete ----------------------------------------------------------------

type tomteSkillDeleteTool struct {
	server *Server
	ctx    context.Context
}

func (t *tomteSkillDeleteTool) Name() string { return tomteSkillDeleteToolName }

func (t *tomteSkillDeleteTool) Description() string {
	return "Delete a Tomte skill: it stops being injected into Tomte turns immediately. Irreversible. Requires operator approval unless this thread is unmanaged."
}

func (t *tomteSkillDeleteTool) Parameters() map[string]string {
	return map[string]string{"skill_id": "Skill id to delete (see tomte_skill_list)"}
}

func (t *tomteSkillDeleteTool) Execute(args map[string]any) toolpkg.ToolResult {
	id, err := skillIDArg(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := t.server.store.DeleteTomteSkill(id); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{"deleted": true, "skill_id": id})
}

// --- argument parsing ---------------------------------------------------------------

// skillWriteRequestFromArgs maps tool arguments onto tomteSkillWriteRequest,
// setting a pointer only for keys actually present so an update never wipes an
// omitted field.
func skillWriteRequestFromArgs(args map[string]any) (tomteSkillWriteRequest, error) {
	var req tomteSkillWriteRequest
	var err error
	if req.Name, err = toolStringPtr(args, "name", "name"); err != nil {
		return req, err
	}
	if req.Description, err = toolStringPtr(args, "description", "description"); err != nil {
		return req, err
	}
	if req.BodyMD, err = toolStringPtr(args, "body_md", "body_md", "bodyMd"); err != nil {
		return req, err
	}
	if req.TomteIDs, err = toolStringList(args, "tomte_ids", "tomte_ids", "tomteIds"); err != nil {
		return req, err
	}
	if req.Enabled, err = toolBoolPtr(args, "enabled", "enabled"); err != nil {
		return req, err
	}
	return req, nil
}

// tomteSkillCreateReason summarises a tomte_skill_create call for the approval card.
func tomteSkillCreateReason(args map[string]any) string {
	name := parseOptionalString(args, "name")
	reason := fmt.Sprintf("create tomte skill %q", name)
	if ids := parseOptionalString(args, "tomte_ids", "tomteIds"); ids != "" {
		reason += " scoped to " + tomteExcerpt(ids, 120)
	} else {
		reason += " (shared across all Tomtes)"
	}
	return reason
}

// tomteSkillUpdateReason summarises a tomte_skill_update call for the approval card.
func tomteSkillUpdateReason(args map[string]any) string {
	reason := "update tomte skill " + skillIDFromArgsOrEmpty(args)
	var changes []string
	if v := parseOptionalString(args, "name"); v != "" {
		changes = append(changes, "name="+v)
	}
	if _, ok := toolArg(args, "body_md", "bodyMd"); ok {
		changes = append(changes, "body_md updated")
	}
	if _, ok := toolArg(args, "tomte_ids", "tomteIds"); ok {
		changes = append(changes, "tomte_ids updated")
	}
	if _, ok := toolArg(args, "enabled"); ok {
		changes = append(changes, "enabled updated")
	}
	if len(changes) > 0 {
		reason += " (" + strings.Join(changes, ", ") + ")"
	}
	return reason
}
