// Package automations is the Workbench event-automations engine: operator-
// declared rules map session/PR events to actions (enqueue a message, start a
// loop, notify a webhook).
//
// Doctrine: rules, guards, and sequencing live in harness code, never in model
// behavior. Every evaluation of a matching rule — executed, skipped, or failed
// — produces a RunRecord handed to the RunRecorder (escalate loudly, degrade
// never silently). Three guards bound storms: a recursion guard (an event
// produced by an automation never triggers another), a per-(rule, thread)
// cooldown, and a per-rule sliding hourly cap.
//
// The package is dependency-injected (Dispatcher, RuleSource, RunRecorder,
// clock) and imports nothing from the rest of the workbench.
package automations

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Trigger events.
const (
	TriggerTurnEnded      = "turn.ended"
	TriggerPRCheckFailed  = "pr.check_failed"
	TriggerPRChecksGreen  = "pr.checks_green"
	TriggerDecisionHeld   = "decision.held"
	TriggerLoopCompleted  = "loop.completed"
	TriggerLoopFailed     = "loop.failed"
	TriggerLoopExhausted  = "loop.exhausted"
	TriggerSessionStopped = "session.stopped"
)

// ValidTriggerEvents lists every supported trigger.
var ValidTriggerEvents = []string{
	TriggerTurnEnded,
	TriggerPRCheckFailed,
	TriggerPRChecksGreen,
	TriggerDecisionHeld,
	TriggerLoopCompleted,
	TriggerLoopFailed,
	TriggerLoopExhausted,
	TriggerSessionStopped,
}

// IsValidTriggerEvent reports whether s is a supported trigger.
func IsValidTriggerEvent(s string) bool { return contains(ValidTriggerEvents, s) }

// Action kinds.
const (
	ActionEnqueueMessage = "enqueue_message"
	ActionStartLoop      = "start_loop"
	ActionWebhookNotify  = "webhook_notify"
)

// ValidActionKinds lists every supported action.
var ValidActionKinds = []string{ActionEnqueueMessage, ActionStartLoop, ActionWebhookNotify}

// IsValidActionKind reports whether s is a supported action kind.
func IsValidActionKind(s string) bool { return contains(ValidActionKinds, s) }

var validLoopKinds = []string{"verify-until-green", "implement-review-fix", "queue-drain"}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Guardrail bounds.
const (
	DefaultCooldownSeconds = 30
	MinCooldownSeconds     = 5
	MaxCooldownSeconds     = 86400 // bounds the cooldown map's memory horizon
	DefaultMaxFiresPerHour = 10
	HardMaxFiresPerHour    = 60
	DefaultActionTimeout   = 15 * time.Second
	maxLoopIterations      = 50
	maxTemplateValueRunes  = 4000
	cooldownPruneThreshold = 4096
)

// RunOutcome constants.
const (
	OutcomeExecuted          = "executed"
	OutcomeSkippedCooldown   = "skipped_cooldown"
	OutcomeSkippedRateLimit  = "skipped_rate_limit"
	OutcomeSkippedRecursion  = "skipped_recursion"
	OutcomeFailed            = "failed"
	ruleSourceFailureRuleID  = "rule_source"
	ruleSourceFailureOutcome = OutcomeFailed
)

// RuleFilter narrows a rule to events whose payload satisfies every set
// predicate (unset predicates match everything).
type RuleFilter struct {
	State       string `json:"state,omitempty"`         // exact match on payload["state"]
	BranchGlob  string `json:"branch_glob,omitempty"`   // path glob on payload["branch"]
	Contains    string `json:"contains,omitempty"`      // case-insensitive substring of payload text/summary/error
	MinExitCode *int   `json:"min_exit_code,omitempty"` // payload["exit_code"] >= MinExitCode
}

// Rule is one operator-declared automation.
type Rule struct {
	ID              string          `json:"id"`
	ProjectID       string          `json:"project_id,omitempty"` // empty = matches all projects
	Name            string          `json:"name"`
	Enabled         bool            `json:"enabled"`
	TriggerEvent    string          `json:"trigger_event"`
	Filter          RuleFilter      `json:"filter"`
	ActionKind      string          `json:"action_kind"`
	ActionConfig    json.RawMessage `json:"action_config"`
	CooldownSeconds int             `json:"cooldown_seconds"`   // default 30, min 5
	MaxFiresPerHour int             `json:"max_fires_per_hour"` // default 10, hard cap 60
	CreatedAt       string          `json:"created_at,omitempty"`
	UpdatedAt       string          `json:"updated_at,omitempty"`
}

// Event is one occurrence offered to the engine.
type Event struct {
	Kind            string         `json:"kind"`
	ProjectID       string         `json:"project_id,omitempty"`
	ThreadID        string         `json:"thread_id,omitempty"`
	SessionID       string         `json:"session_id,omitempty"`
	OriginRuleID    string         `json:"origin_rule_id,omitempty"` // set if produced by an automation
	AutomationDepth int            `json:"automation_depth,omitempty"`
	Payload         map[string]any `json:"payload,omitempty"`
	TS              time.Time      `json:"ts"`
}

// RunRecord is the audit row for one (rule, event) evaluation.
type RunRecord struct {
	ID         string    `json:"id"`
	RuleID     string    `json:"rule_id"`
	ThreadID   string    `json:"thread_id"`
	EventKind  string    `json:"event_kind"`
	Outcome    string    `json:"outcome"`
	Error      string    `json:"error,omitempty"`
	DurationMS int64     `json:"duration_ms"`
	CreatedAt  time.Time `json:"created_at"`
}

// Dispatcher performs the effects of actions. depth/originRuleID must be
// stamped onto any event the effect causes so the recursion guard can see it.
type Dispatcher interface {
	EnqueueMessage(ctx context.Context, threadID, prompt, originRuleID string, depth int) error
	StartLoop(ctx context.Context, threadID string, actionConfig json.RawMessage, originRuleID string, depth int) error
	SendWebhook(ctx context.Context, url string, event Event, rule Rule) error
}

// RuleSource returns the current rule set (queried on every event so edits
// take effect immediately).
type RuleSource func() ([]Rule, error)

// RunRecorder receives every RunRecord the engine produces.
type RunRecorder func(RunRecord)

// EngineConfig wires the engine's dependencies.
type EngineConfig struct {
	Rules         RuleSource
	Dispatcher    Dispatcher
	Recorder      RunRecorder
	Now           func() time.Time // default time.Now
	ActionTimeout time.Duration    // per-action bound; default 15s
}

// Engine evaluates events against rules. Safe for concurrent use.
type Engine struct {
	rules      RuleSource
	dispatcher Dispatcher
	recorder   RunRecorder
	now        func() time.Time
	timeout    time.Duration

	mu       sync.Mutex
	lastFire map[cooldownKey]time.Time
	fires    map[string][]time.Time // rule ID -> fire times within the last hour
}

type cooldownKey struct{ ruleID, threadID string }

// NewEngine builds an engine, defaulting the clock, recorder and timeout.
func NewEngine(cfg EngineConfig) *Engine {
	e := &Engine{
		rules:      cfg.Rules,
		dispatcher: cfg.Dispatcher,
		recorder:   cfg.Recorder,
		now:        cfg.Now,
		timeout:    cfg.ActionTimeout,
		lastFire:   map[cooldownKey]time.Time{},
		fires:      map[string][]time.Time{},
	}
	if e.now == nil {
		e.now = time.Now
	}
	if e.recorder == nil {
		e.recorder = func(RunRecord) {}
	}
	if e.timeout <= 0 {
		e.timeout = DefaultActionTimeout
	}
	return e
}

// normalizeLimits applies the default/min/max guardrail bounds.
func normalizeLimits(r *Rule) {
	switch {
	case r.CooldownSeconds <= 0:
		r.CooldownSeconds = DefaultCooldownSeconds
	case r.CooldownSeconds < MinCooldownSeconds:
		r.CooldownSeconds = MinCooldownSeconds
	case r.CooldownSeconds > MaxCooldownSeconds:
		r.CooldownSeconds = MaxCooldownSeconds
	}
	switch {
	case r.MaxFiresPerHour <= 0:
		r.MaxFiresPerHour = DefaultMaxFiresPerHour
	case r.MaxFiresPerHour > HardMaxFiresPerHour:
		r.MaxFiresPerHour = HardMaxFiresPerHour
	}
}

type enqueueConfig struct {
	Prompt       string `json:"prompt"`
	TargetThread string `json:"target_thread"`
}

type loopConfig struct {
	Kind          string `json:"kind"`
	VerifyCommand string `json:"verify_command"`
	MaxIterations int    `json:"max_iterations"`
}

type webhookConfig struct {
	URL       string `json:"url"`
	SecretRef string `json:"secret_ref"`
}

func decodeStrict(raw json.RawMessage, v any) error {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return errors.New("action_config is required")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid action_config: %w", err)
	}
	return nil
}

// ValidateRule checks r and clamps its guardrail fields in place.
func (e *Engine) ValidateRule(r *Rule) error {
	if r == nil {
		return errors.New("rule is nil")
	}
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("rule name is required")
	}
	if !IsValidTriggerEvent(r.TriggerEvent) {
		return fmt.Errorf("unsupported trigger_event %q", r.TriggerEvent)
	}
	if !IsValidActionKind(r.ActionKind) {
		return fmt.Errorf("unsupported action_kind %q", r.ActionKind)
	}
	if r.Filter.BranchGlob != "" {
		if _, err := path.Match(r.Filter.BranchGlob, ""); err != nil {
			return fmt.Errorf("invalid branch_glob: %w", err)
		}
	}
	switch r.ActionKind {
	case ActionEnqueueMessage:
		var c enqueueConfig
		if err := decodeStrict(r.ActionConfig, &c); err != nil {
			return err
		}
		if strings.TrimSpace(c.Prompt) == "" {
			return errors.New("enqueue_message requires a non-empty prompt")
		}
	case ActionStartLoop:
		var c loopConfig
		if err := decodeStrict(r.ActionConfig, &c); err != nil {
			return err
		}
		if !contains(validLoopKinds, c.Kind) {
			return fmt.Errorf("start_loop kind %q must be one of %s", c.Kind, strings.Join(validLoopKinds, ", "))
		}
		if c.Kind == "verify-until-green" && strings.TrimSpace(c.VerifyCommand) == "" {
			return errors.New("start_loop verify-until-green requires verify_command")
		}
		if c.MaxIterations < 0 || c.MaxIterations > maxLoopIterations {
			return fmt.Errorf("start_loop max_iterations must be 0..%d", maxLoopIterations)
		}
	case ActionWebhookNotify:
		var c webhookConfig
		if err := decodeStrict(r.ActionConfig, &c); err != nil {
			return err
		}
		u, err := url.Parse(c.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("webhook_notify requires an absolute http(s) url")
		}
		// secret_ref is reserved for HMAC signing, which is not implemented.
		// Accepting it would let an operator believe deliveries are signed
		// when they are not, so it is rejected loudly instead.
		if strings.TrimSpace(c.SecretRef) != "" {
			return errors.New("webhook secret_ref signing is not yet supported")
		}
	}
	normalizeLimits(r)
	return nil
}

// Matches reports whether rule applies to ev (enabled, trigger, project, filter).
func (e *Engine) Matches(rule Rule, ev Event) bool {
	if !rule.Enabled || rule.TriggerEvent != ev.Kind {
		return false
	}
	if rule.ProjectID != "" && rule.ProjectID != ev.ProjectID {
		return false
	}
	f := rule.Filter
	if f.State != "" && payloadString(ev.Payload, "state") != f.State {
		return false
	}
	if f.BranchGlob != "" {
		branch := payloadString(ev.Payload, "branch")
		if branch == "" {
			return false
		}
		if ok, err := path.Match(f.BranchGlob, branch); err != nil || !ok {
			return false
		}
	}
	if f.Contains != "" {
		needle := strings.ToLower(f.Contains)
		found := false
		for _, k := range []string{"text", "summary", "error"} {
			if strings.Contains(strings.ToLower(payloadString(ev.Payload, k)), needle) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if f.MinExitCode != nil {
		code, ok := payloadInt(ev.Payload, "exit_code")
		if !ok || code < *f.MinExitCode {
			return false
		}
	}
	return true
}

func payloadString(p map[string]any, key string) string {
	switch v := p[key].(type) {
	case nil:
		return ""
	case string:
		return v
	case fmt.Stringer:
		return v.String()
	case error:
		return v.Error()
	default:
		return fmt.Sprint(v)
	}
}

func payloadInt(p map[string]any, key string) (int, bool) {
	switch v := p[key].(type) {
	case int:
		return v, true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case float32:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i), true
		}
		if f, err := v.Float64(); err == nil {
			return int(f), true
		}
	}
	return 0, false
}

var templateVar = regexp.MustCompile(`\{\{\s*([a-z_]+)\s*\}\}`)

// RenderPromptTemplate expands {{thread_id}}, {{project_id}}, {{event_kind}},
// {{branch}}, {{error}} and {{summary}} in one pass: substituted values are
// never re-expanded, are length-bounded, and unknown placeholders are left
// untouched.
func RenderPromptTemplate(tmpl string, ev Event) string {
	return templateVar.ReplaceAllStringFunc(tmpl, func(m string) string {
		var val string
		switch templateVar.FindStringSubmatch(m)[1] {
		case "thread_id":
			val = ev.ThreadID
		case "project_id":
			val = ev.ProjectID
		case "event_kind":
			val = ev.Kind
		case "branch":
			val = payloadString(ev.Payload, "branch")
		case "error":
			val = payloadString(ev.Payload, "error")
		case "summary":
			val = payloadString(ev.Payload, "summary")
		default:
			return m
		}
		if r := []rune(val); len(r) > maxTemplateValueRunes {
			val = string(r[:maxTemplateValueRunes]) + "…"
		}
		return val
	})
}

func newRunID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("autorun_%d", time.Now().UnixNano())
	}
	return "autorun_" + hex.EncodeToString(b[:])
}

// HandleEvent evaluates every rule against ev and returns one RunRecord per
// matching rule (also delivered to the RunRecorder). A rule-source failure is
// reported loudly as a single failed record with RuleID "rule_source".
func (e *Engine) HandleEvent(ctx context.Context, ev Event) []RunRecord {
	start := e.now()
	if ev.TS.IsZero() {
		ev.TS = start
	}
	var rules []Rule
	if e.rules != nil {
		var err error
		if rules, err = e.rules(); err != nil {
			rec := RunRecord{
				ID: newRunID(), RuleID: ruleSourceFailureRuleID, ThreadID: ev.ThreadID, EventKind: ev.Kind,
				Outcome: ruleSourceFailureOutcome, Error: "load rules: " + err.Error(), CreatedAt: start,
			}
			e.recorder(rec)
			return []RunRecord{rec}
		}
	}

	var out []RunRecord
	for _, rule := range rules {
		if !e.Matches(rule, ev) {
			continue
		}
		normalizeLimits(&rule)
		rec := e.evaluate(ctx, rule, ev)
		e.recorder(rec)
		out = append(out, rec)
	}
	return out
}

func (e *Engine) evaluate(ctx context.Context, rule Rule, ev Event) RunRecord {
	begin := e.now()
	rec := RunRecord{
		ID: newRunID(), RuleID: rule.ID, ThreadID: ev.ThreadID, EventKind: ev.Kind, CreatedAt: begin,
	}
	finish := func(outcome, errMsg string) RunRecord {
		rec.Outcome, rec.Error = outcome, errMsg
		rec.DurationMS = e.now().Sub(begin).Milliseconds()
		return rec
	}

	// 1. Recursion guard: automation-produced events never re-trigger automations.
	if ev.AutomationDepth >= 1 || (ev.OriginRuleID != "" && ev.OriginRuleID == rule.ID) {
		return finish(OutcomeSkippedRecursion, "event originated from an automation (depth/origin guard)")
	}

	// 2+3. Cooldown and hourly cap, checked and reserved atomically so
	// concurrent events cannot both slip through.
	if outcome, msg := e.reserve(rule, ev.ThreadID, begin); outcome != "" {
		return finish(outcome, msg)
	}

	// 4. Dispatch, bounded.
	if err := e.dispatch(ctx, rule, ev); err != nil {
		return finish(OutcomeFailed, err.Error())
	}
	return finish(OutcomeExecuted, "")
}

// reserve applies the cooldown and hourly guards and, if both pass, records
// the fire. Failed dispatches still count (a failing action must not be
// hammered).
func (e *Engine) reserve(rule Rule, threadID string, now time.Time) (outcome, msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()

	key := cooldownKey{rule.ID, threadID}
	cooldown := time.Duration(rule.CooldownSeconds) * time.Second
	if last, ok := e.lastFire[key]; ok && now.Sub(last) < cooldown {
		return OutcomeSkippedCooldown, fmt.Sprintf("cooldown %ds not elapsed for thread", rule.CooldownSeconds)
	}

	window := e.fires[rule.ID][:0:0]
	for _, t := range e.fires[rule.ID] {
		if now.Sub(t) < time.Hour {
			window = append(window, t)
		}
	}
	if len(window) >= rule.MaxFiresPerHour {
		e.fires[rule.ID] = window
		return OutcomeSkippedRateLimit, fmt.Sprintf("rule fired %d times in the last hour (max %d)", len(window), rule.MaxFiresPerHour)
	}

	e.fires[rule.ID] = append(window, now)
	e.lastFire[key] = now
	if len(e.lastFire) > cooldownPruneThreshold {
		for k, t := range e.lastFire {
			if now.Sub(t) > time.Duration(MaxCooldownSeconds)*time.Second {
				delete(e.lastFire, k)
			}
		}
	}
	return "", ""
}

func (e *Engine) dispatch(parent context.Context, rule Rule, ev Event) (err error) {
	if e.dispatcher == nil {
		return errors.New("no dispatcher configured")
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("dispatcher panic: %v", r)
		}
	}()
	ctx, cancel := context.WithTimeout(parent, e.timeout)
	defer cancel()

	depth := ev.AutomationDepth + 1
	switch rule.ActionKind {
	case ActionEnqueueMessage:
		var c enqueueConfig
		if err := json.Unmarshal(rule.ActionConfig, &c); err != nil {
			return fmt.Errorf("invalid action_config: %w", err)
		}
		target := ev.ThreadID
		if c.TargetThread != "" && c.TargetThread != "same" {
			target = c.TargetThread
		}
		if target == "" {
			return errors.New("enqueue_message has no target thread")
		}
		return e.dispatcher.EnqueueMessage(ctx, target, RenderPromptTemplate(c.Prompt, ev), rule.ID, depth)
	case ActionStartLoop:
		if ev.ThreadID == "" {
			return errors.New("start_loop has no target thread")
		}
		return e.dispatcher.StartLoop(ctx, ev.ThreadID, rule.ActionConfig, rule.ID, depth)
	case ActionWebhookNotify:
		var c webhookConfig
		if err := json.Unmarshal(rule.ActionConfig, &c); err != nil {
			return fmt.Errorf("invalid action_config: %w", err)
		}
		return e.dispatcher.SendWebhook(ctx, c.URL, ev, rule)
	default:
		return fmt.Errorf("unsupported action_kind %q", rule.ActionKind)
	}
}
