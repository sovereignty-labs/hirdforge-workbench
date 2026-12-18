// Event automations (Phase 3): the HTTP API, the live server-backed action
// dispatcher, and the event-bus bridge for pkg/automations.
//
//   - GET    /api/v1/automations                     list rules (?project_id=)
//   - POST   /api/v1/automations                     create a rule
//   - GET    /api/v1/automations/{ruleId}            one rule + recent runs
//   - PATCH  /api/v1/automations/{ruleId}            merge fields onto a rule
//   - DELETE /api/v1/automations/{ruleId}            delete a rule (+ its runs)
//   - GET    /api/v1/automations/{ruleId}/runs       run history (?limit=)
//   - POST   /api/v1/automations/{ruleId}/test       dry-run / explicit execute
//
// Doctrine: rules, guards and sequencing live in harness code (the engine);
// the server only supplies the effects. Every evaluation is persisted as a run
// row (escalate loudly); dispatchAutomationEvent never blocks the caller.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/automations"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/loops"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

const (
	automationWebhookTimeout = 10 * time.Second
	automationRunsDefault    = 50
	automationRunsMax        = 200
)

// --- store <-> engine conversion -------------------------------------------

// automationRuleFromStore converts the persisted form to the engine form. A
// stored filter that no longer parses is an error (the caller reports it
// loudly) rather than silently matching everything.
func automationRuleFromStore(sr storepkg.AutomationRule) (automations.Rule, error) {
	r := automations.Rule{
		ID:              sr.ID,
		ProjectID:       sr.ProjectID,
		Name:            sr.Name,
		Enabled:         sr.Enabled,
		TriggerEvent:    sr.TriggerEvent,
		ActionKind:      sr.ActionKind,
		ActionConfig:    sr.ActionConfig,
		CooldownSeconds: sr.CooldownSeconds,
		MaxFiresPerHour: sr.MaxFiresPerHour,
		CreatedAt:       sr.CreatedAt,
		UpdatedAt:       sr.UpdatedAt,
	}
	if f := strings.TrimSpace(string(sr.Filter)); f != "" && f != "null" {
		if err := json.Unmarshal(sr.Filter, &r.Filter); err != nil {
			return automations.Rule{}, fmt.Errorf("rule %s: invalid stored filter: %w", sr.ID, err)
		}
	}
	return r, nil
}

func automationRuleToStore(r automations.Rule) (storepkg.AutomationRule, error) {
	filter, err := json.Marshal(r.Filter)
	if err != nil {
		return storepkg.AutomationRule{}, err
	}
	return storepkg.AutomationRule{
		ID:              r.ID,
		ProjectID:       r.ProjectID,
		Name:            r.Name,
		Enabled:         r.Enabled,
		TriggerEvent:    r.TriggerEvent,
		Filter:          filter,
		ActionKind:      r.ActionKind,
		ActionConfig:    r.ActionConfig,
		CooldownSeconds: r.CooldownSeconds,
		MaxFiresPerHour: r.MaxFiresPerHour,
		CreatedAt:       r.CreatedAt,
		UpdatedAt:       r.UpdatedAt,
	}, nil
}

func automationRunFromEngine(rec automations.RunRecord) storepkg.AutomationRun {
	return storepkg.AutomationRun{
		ID:         rec.ID,
		RuleID:     rec.RuleID,
		ThreadID:   rec.ThreadID,
		EventKind:  rec.EventKind,
		Outcome:    rec.Outcome,
		Error:      rec.Error,
		DurationMS: rec.DurationMS,
		CreatedAt:  rec.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// --- engine wiring ----------------------------------------------------------

// initAutomationsEngine builds the live engine over the store, the persistent
// run recorder and the server-backed dispatcher.
func (s *Server) initAutomationsEngine() {
	s.automationsEngine = s.newAutomationsEngine(func() ([]automations.Rule, error) {
		stored, err := s.store.ListAutomationRules("")
		if err != nil {
			return nil, err
		}
		out := make([]automations.Rule, 0, len(stored))
		for _, sr := range stored {
			r, err := automationRuleFromStore(sr)
			if err != nil {
				// Loud, per-rule: one corrupt row must not disable the rest.
				s.logf("automations.rule_skipped rule=%s: %v", sr.ID, err)
				continue
			}
			out = append(out, r)
		}
		return out, nil
	})
}

func (s *Server) newAutomationsEngine(rules automations.RuleSource) *automations.Engine {
	return automations.NewEngine(automations.EngineConfig{
		Rules:      rules,
		Dispatcher: &automationDispatcher{s: s},
		Recorder:   s.recordAutomationRun,
	})
}

// recordAutomationRun persists one evaluation. Synthetic "rule_source"
// failures have no rule row to hang a run off, so they are logged loudly.
func (s *Server) recordAutomationRun(rec automations.RunRecord) {
	if rec.RuleID == "rule_source" {
		s.logf("automations.rule_source_failed event=%s thread=%s: %s", rec.EventKind, rec.ThreadID, rec.Error)
		return
	}
	if err := s.store.RecordAutomationRun(automationRunFromEngine(rec)); err != nil {
		s.logf("persist.fault op=record_automation_run rule=%s: %v", rec.RuleID, err)
	}
}

// automationDispatcher performs automation effects against the live server.
type automationDispatcher struct{ s *Server }

func (d *automationDispatcher) EnqueueMessage(ctx context.Context, threadID, prompt, originRuleID string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	th, ok := d.s.store.GetThread(threadID)
	if !ok {
		return fmt.Errorf("thread %s not found", threadID)
	}
	if th.ArchivedAt != nil {
		return fmt.Errorf("thread %s is archived", threadID)
	}
	item, err := d.s.enqueueQueuedMessage(threadID, prompt, storepkg.QueueModeQueue, systemAutomationOpID)
	if err != nil {
		return err
	}
	// Recursion guard: remember that this queued message is an automation's
	// effect, so the turn it eventually starts (and that turn's events) carry
	// the provenance. Cleaned on pop/claim/cancel.
	d.s.setQueueOrigin(item.ID, automationOrigin{ruleID: originRuleID, depth: depth, threadID: threadID})
	d.s.emitQueueUpdated(threadID, "enqueued", &item)
	return nil
}

func (d *automationDispatcher) StartLoop(ctx context.Context, threadID string, actionConfig json.RawMessage, originRuleID string, depth int) error {
	if d.s.loopsEngine == nil {
		return errors.New("loops engine not initialized")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := d.s.store.GetThread(threadID); !ok {
		return fmt.Errorf("thread %s not found", threadID)
	}
	spec, err := loopSpecFromActionConfig(threadID, actionConfig)
	if err != nil {
		return err
	}
	row, err := d.s.store.CreateLoopRun(storepkg.LoopRun{
		ThreadID:        threadID,
		Kind:            spec.Kind,
		Status:          "running",
		Goal:            spec.Goal,
		VerifyCommand:   spec.VerifyCommand,
		MaxIterations:   spec.MaxIterations,
		MaxWallClockSec: int(spec.MaxWallClock / time.Second),
	})
	if err != nil {
		return err
	}
	spec.ID = row.ID
	// Recursion guard: record the origin BEFORE the engine starts, so the
	// loop's very first event (and every session it launches) is stamped.
	d.s.setLoopOrigin(row.ID, automationOrigin{ruleID: originRuleID, depth: depth})
	// The loop outlives the action's bounded context: it runs on the server's
	// process-scoped context (its own MaxWallClock bounds it).
	if _, err := d.s.loopsEngine.Start(d.s.bgContext(), spec); err != nil {
		d.s.dropLoopOrigin(row.ID)
		reason := "start failed: " + err.Error()
		fin := time.Now().UTC().Format(time.RFC3339Nano)
		if uerr := d.s.store.UpdateLoopRun(row.ID, "failed", 0, reason, &fin); uerr != nil {
			d.s.logf("persist.fault op=update_loop_run loop=%s: %v", row.ID, uerr)
		}
		return err
	}
	return nil
}

// loopSpecFromActionConfig decodes a start_loop action_config over
// loops.NewSpec (stop_on_error defaults true), pins the thread, and validates
// it with the loop engine's own rules. Shared by rule validation (so an
// out-of-range max_iterations is a 400 at save time) and by StartLoop (so the
// fire-time check is the same check).
func loopSpecFromActionConfig(threadID string, actionConfig json.RawMessage) (loops.Spec, error) {
	var probe struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(actionConfig, &probe); err != nil {
		return loops.Spec{}, fmt.Errorf("invalid action_config: %w", err)
	}
	spec := loops.NewSpec(threadID, probe.Kind)
	if err := json.Unmarshal(actionConfig, &spec); err != nil {
		return loops.Spec{}, fmt.Errorf("invalid action_config: %w", err)
	}
	spec.ThreadID = threadID // the event's thread wins over anything in the config
	if err := loops.ValidateSpec(&spec); err != nil {
		return loops.Spec{}, err
	}
	return spec, nil
}

func (d *automationDispatcher) SendWebhook(ctx context.Context, rawURL string, ev automations.Event, rule automations.Rule) error {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("webhook url must be an absolute http(s) url")
	}
	body, err := json.Marshal(map[string]any{
		"event": ev,
		"rule":  map[string]any{"id": rule.ID, "name": rule.Name, "trigger_event": rule.TriggerEvent},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workbench-Event", ev.Kind)
	req.Header.Set("X-Workbench-Rule-ID", rule.ID)
	// Never follow redirects: the operator-declared URL is the only
	// destination a webhook may reach (a 3xx must not bounce the event body to
	// a host the rule never named). The 3xx surfaces as a non-2xx failure.
	client := &http.Client{
		Timeout:       automationWebhookTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("webhook request failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhook responded %s", resp.Status)
	}
	return nil
}

// --- event-bus bridge -------------------------------------------------------

// dispatchAutomationEvent offers one server event to the automations engine.
// It is a fast no-op for non-trigger kinds and never blocks the caller: the
// evaluation (including action dispatch) runs on its own goroutine, bounded by
// the engine's per-action timeout and the server's background context.
func (s *Server) dispatchAutomationEvent(kind string, refs eventRefs, payload map[string]any) {
	eng := s.automationsEngine
	if eng == nil || !automations.IsValidTriggerEvent(kind) {
		return
	}
	ctx := s.bgContext()
	// Track the goroutine so Close can drain it before the store closes, and
	// refuse new work once shutdown has begun: everything below (including the
	// project lookup) touches the store, so it must all run inside the tracked
	// goroutine, after the closing check.
	s.automationsMu.Lock()
	if s.automationsClosing || ctx.Err() != nil {
		s.automationsMu.Unlock()
		return
	}
	s.automationsWG.Add(1)
	s.automationsMu.Unlock()

	ts := time.Now().UTC()
	go func() {
		defer s.automationsWG.Done()
		defer func() {
			// A persistence fault (the store panics with Fault) must not
			// take the process down from a detached goroutine: loud log.
			if r := recover(); r != nil {
				s.logf("automations.dispatch_panic kind=%s thread=%s: %v", kind, refs.threadID, r)
			}
		}()
		projectID := refs.projectID
		if projectID == "" && refs.threadID != "" && s.store != nil {
			if th, ok := s.store.GetThread(refs.threadID); ok {
				projectID = th.ProjectID
			}
		}
		ev := automations.Event{
			Kind:      kind,
			ProjectID: projectID,
			ThreadID:  refs.threadID,
			SessionID: refs.sessionID,
			Payload:   payload,
			TS:        ts,
		}
		if v, ok := payload["origin_rule_id"].(string); ok {
			ev.OriginRuleID = v
		}
		if n, ok := automationPayloadInt(payload["automation_depth"]); ok {
			ev.AutomationDepth = n
		}
		eng.HandleEvent(ctx, ev)
	}()
}

func automationPayloadInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	}
	return 0, false
}

// --- routes -----------------------------------------------------------------

func (s *Server) registerAutomationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/automations", s.handleListAutomations)
	mux.HandleFunc("POST /api/v1/automations", s.handleCreateAutomation)
	mux.HandleFunc("GET /api/v1/automations/{ruleId}", s.handleGetAutomation)
	mux.HandleFunc("PATCH /api/v1/automations/{ruleId}", s.handleUpdateAutomation)
	mux.HandleFunc("DELETE /api/v1/automations/{ruleId}", s.handleDeleteAutomation)
	mux.HandleFunc("GET /api/v1/automations/{ruleId}/runs", s.handleListAutomationRuns)
	mux.HandleFunc("POST /api/v1/automations/{ruleId}/test", s.handleTestAutomation)
}

// validateAutomationRule runs the engine's rule validation (clamping the
// guardrail fields in place) and the project-existence check.
func (s *Server) validateAutomationRule(r *automations.Rule) error {
	if s.automationsEngine == nil {
		return errUnavailable("automations engine not initialized")
	}
	if err := s.automationsEngine.ValidateRule(r); err != nil {
		return errInvalid(err.Error())
	}
	if r.ActionKind == automations.ActionStartLoop {
		// Validate with the loop engine's own rules (per-kind iteration caps
		// etc.) so a bad config fails at save time, not on every fire. The
		// thread is a placeholder: the event's thread is pinned at fire time.
		if _, err := loopSpecFromActionConfig("validate", r.ActionConfig); err != nil {
			return errInvalid("start_loop action_config: " + strings.TrimPrefix(err.Error(), loops.ErrInvalidSpec.Error()+": "))
		}
	}
	if r.ProjectID != "" {
		if _, ok := s.store.GetProject(r.ProjectID); !ok {
			return errInvalid("project " + r.ProjectID + " not found")
		}
	}
	return nil
}

func (s *Server) loadAutomationRule(id string) (automations.Rule, error) {
	sr, err := s.store.GetAutomationRule(id)
	if err != nil {
		return automations.Rule{}, err
	}
	r, err := automationRuleFromStore(sr)
	if err != nil {
		return automations.Rule{}, errInternal(err.Error())
	}
	return r, nil
}

func (s *Server) handleListAutomations(w http.ResponseWriter, r *http.Request) {
	stored, err := s.store.ListAutomationRules(strings.TrimSpace(r.URL.Query().Get("project_id")))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	rules := make([]automations.Rule, 0, len(stored))
	for _, sr := range stored {
		rule, err := automationRuleFromStore(sr)
		if err != nil {
			mapAPIError(w, errInternal(err.Error()))
			return
		}
		rules = append(rules, rule)
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": rules})
}

// automationCreateRequest is automations.Rule with `enabled` optional
// (defaults to true, matching the store column default).
type automationCreateRequest struct {
	Name            string                 `json:"name"`
	ProjectID       string                 `json:"project_id"`
	Enabled         *bool                  `json:"enabled"`
	TriggerEvent    string                 `json:"trigger_event"`
	Filter          automations.RuleFilter `json:"filter"`
	ActionKind      string                 `json:"action_kind"`
	ActionConfig    json.RawMessage        `json:"action_config"`
	CooldownSeconds int                    `json:"cooldown_seconds"`
	MaxFiresPerHour int                    `json:"max_fires_per_hour"`
}

func (s *Server) handleCreateAutomation(w http.ResponseWriter, r *http.Request) {
	var req automationCreateRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	rule := automations.Rule{
		Name:            req.Name,
		ProjectID:       strings.TrimSpace(req.ProjectID),
		Enabled:         req.Enabled == nil || *req.Enabled,
		TriggerEvent:    req.TriggerEvent,
		Filter:          req.Filter,
		ActionKind:      req.ActionKind,
		ActionConfig:    req.ActionConfig,
		CooldownSeconds: req.CooldownSeconds,
		MaxFiresPerHour: req.MaxFiresPerHour,
	}
	if err := s.validateAutomationRule(&rule); err != nil {
		mapAPIError(w, err)
		return
	}
	sr, err := automationRuleToStore(rule)
	if err != nil {
		mapAPIError(w, errInternal(err.Error()))
		return
	}
	created, err := s.store.CreateAutomationRule(sr)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	out, err := automationRuleFromStore(created)
	if err != nil {
		mapAPIError(w, errInternal(err.Error()))
		return
	}
	s.event("automation.rule_created", eventRefs{projectID: out.ProjectID}, map[string]any{"rule_id": out.ID, "trigger_event": out.TriggerEvent, "action_kind": out.ActionKind})
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleGetAutomation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("ruleId")
	rule, err := s.loadAutomationRule(id)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	runs, err := s.store.ListAutomationRuns(id, automationRunsDefault)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rule": rule, "runs": runs})
}

// automationPatch holds only the fields the client supplied.
type automationPatch struct {
	Name            *string                 `json:"name"`
	ProjectID       *string                 `json:"project_id"`
	Enabled         *bool                   `json:"enabled"`
	TriggerEvent    *string                 `json:"trigger_event"`
	Filter          *automations.RuleFilter `json:"filter"`
	ActionKind      *string                 `json:"action_kind"`
	ActionConfig    json.RawMessage         `json:"action_config"`
	CooldownSeconds *int                    `json:"cooldown_seconds"`
	MaxFiresPerHour *int                    `json:"max_fires_per_hour"`
}

func (s *Server) handleUpdateAutomation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("ruleId")
	rule, err := s.loadAutomationRule(id)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	var p automationPatch
	if err := jsonDecodeBody(r, &p); err != nil {
		mapAPIError(w, err)
		return
	}
	if p.Name != nil {
		rule.Name = *p.Name
	}
	if p.ProjectID != nil {
		rule.ProjectID = strings.TrimSpace(*p.ProjectID)
	}
	if p.Enabled != nil {
		rule.Enabled = *p.Enabled
	}
	if p.TriggerEvent != nil {
		rule.TriggerEvent = *p.TriggerEvent
	}
	if p.Filter != nil {
		rule.Filter = *p.Filter
	}
	if p.ActionKind != nil {
		rule.ActionKind = *p.ActionKind
	}
	if len(p.ActionConfig) > 0 {
		rule.ActionConfig = p.ActionConfig
	}
	if p.CooldownSeconds != nil {
		rule.CooldownSeconds = *p.CooldownSeconds
	}
	if p.MaxFiresPerHour != nil {
		rule.MaxFiresPerHour = *p.MaxFiresPerHour
	}
	if err := s.validateAutomationRule(&rule); err != nil {
		mapAPIError(w, err)
		return
	}
	sr, err := automationRuleToStore(rule)
	if err != nil {
		mapAPIError(w, errInternal(err.Error()))
		return
	}
	updated, err := s.store.UpdateAutomationRule(sr)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	out, err := automationRuleFromStore(updated)
	if err != nil {
		mapAPIError(w, errInternal(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDeleteAutomation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("ruleId")
	if err := s.store.DeleteAutomationRule(id); err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("automation.rule_deleted", eventRefs{}, map[string]any{"rule_id": id})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListAutomationRuns(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("ruleId")
	if _, err := s.store.GetAutomationRule(id); err != nil {
		mapAPIError(w, err)
		return
	}
	limit := automationRunsDefault
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			mapAPIError(w, errInvalid("limit must be a positive integer"))
			return
		}
		limit = n
	}
	if limit > automationRunsMax {
		limit = automationRunsMax
	}
	runs, err := s.store.ListAutomationRuns(id, limit)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

type automationTestRequest struct {
	ThreadID  string         `json:"thread_id"`
	ProjectID string         `json:"project_id"`
	Payload   map[string]any `json:"payload"`
	Execute   bool           `json:"execute"`
}

// handleTestAutomation evaluates one rule against a synthetic event of the
// rule's trigger kind. It dispatches only when execute=true AND the rule
// matches AND is enabled. Execution uses a transient engine scoped to this
// one rule (so no other rule fires), sharing the real dispatcher and run
// recorder; guard state (cooldown/hourly cap) is per-engine, so an explicit
// operator test is not throttled by live traffic.
func (s *Server) handleTestAutomation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("ruleId")
	rule, err := s.loadAutomationRule(id)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	if s.automationsEngine == nil {
		mapAPIError(w, errUnavailable("automations engine not initialized"))
		return
	}
	var req automationTestRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	req.ThreadID = strings.TrimSpace(req.ThreadID)
	req.ProjectID = strings.TrimSpace(req.ProjectID)
	if req.ThreadID != "" {
		th, ok := s.store.GetThread(req.ThreadID)
		if !ok {
			mapAPIError(w, errNotFound("thread "+req.ThreadID))
			return
		}
		if req.ProjectID == "" {
			req.ProjectID = th.ProjectID
		}
	}
	ev := automations.Event{
		Kind:      rule.TriggerEvent,
		ProjectID: req.ProjectID,
		ThreadID:  req.ThreadID,
		Payload:   req.Payload,
		TS:        time.Now().UTC(),
	}
	// Evaluate as if enabled so a disabled rule can still be dry-run.
	probe := rule
	probe.Enabled = true
	matched := s.automationsEngine.Matches(probe, ev)

	resp := map[string]any{
		"matched":      matched,
		"rule_enabled": rule.Enabled,
		"executed":     false,
		"runs":         []automations.RunRecord{},
	}
	if rule.ActionKind == automations.ActionEnqueueMessage {
		var c struct {
			Prompt string `json:"prompt"`
		}
		if err := json.Unmarshal(rule.ActionConfig, &c); err == nil {
			resp["rendered_prompt"] = automations.RenderPromptTemplate(c.Prompt, ev)
		}
	}
	if req.Execute && matched {
		if !rule.Enabled {
			mapAPIError(w, errConflict("rule "+id+" is disabled; enable it before executing"))
			return
		}
		eng := s.newAutomationsEngine(func() ([]automations.Rule, error) { return []automations.Rule{rule}, nil })
		runs := eng.HandleEvent(r.Context(), ev)
		if runs == nil {
			runs = []automations.RunRecord{}
		}
		resp["executed"] = true
		resp["runs"] = runs
	}
	writeJSON(w, http.StatusOK, resp)
}
