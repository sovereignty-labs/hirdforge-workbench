package main

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// --- contract envelope (WORKBENCH_SERVER_API_v1.md) -------------------------

// eventEnvelope is every WS frame: one JSON object, one event. session_id is
// null for thread-scoped kinds (snapshot). seq is the monotonic per-thread
// sequence (O16, Phase 6 Task 6.3): assigned by the bus at publish and
// carried on every envelope, the snapshot included (the current seq at
// connect). Clocks skew, sequences don't — seq is the replay mechanism;
// last_event_ts stays the human-readable companion.
type eventEnvelope struct {
	TS        string          `json:"ts"`
	ThreadID  string          `json:"thread_id"`
	SessionID *string         `json:"session_id"`
	Seq       int64           `json:"seq"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
}

func envPayload(v any) (json.RawMessage, error) { return json.Marshal(v) }

func mustEnvelope(threadID string, sessionID *string, kind string, payload any) (eventEnvelope, error) {
	raw, err := envPayload(payload)
	if err != nil {
		return eventEnvelope{}, err
	}
	return eventEnvelope{
		TS:        time.Now().UTC().Format(time.RFC3339),
		ThreadID:  threadID,
		SessionID: sessionID,
		Kind:      kind,
		Payload:   raw,
	}, nil
}

// --- per-thread fan-out bus + O16 replay ring --------------------------------

// replayRingCap is the O16 ring bound (ratified 2026-09-07, Phase 6 spec
// stop-and-ask #3): 512 frames per thread, memory-only.
const replayRingCap = 512

// replayRing is the bounded per-thread history of WS frames (O16, Phase 6
// Task 6.3): the last replayRingCap envelopes, oldest first. It is the
// reconnect-replay source — distinct from the durable lifecycle log
// (different store, different retention; O16's owner line separates them).
// Memory-only, per-thread, dropped on thread archive (replay is for the
// live, not the archive).
type replayRing struct {
	frames []eventEnvelope
}

// push appends env, keeping the last replayRingCap frames oldest-first. Once
// the ring is full it shifts left in place instead of re-slicing: re-slicing
// (`r.frames[len-cap:]`) pins every evicted frame — and its Payload slice —
// inside a backing array that keeps growing, so evicted payloads never become
// GC-eligible. The shift evicts the oldest frame immediately and keeps the
// backing array bounded at replayRingCap.
func (r *replayRing) push(env eventEnvelope) {
	if len(r.frames) < replayRingCap {
		r.frames = append(r.frames, env)
		return
	}
	copy(r.frames, r.frames[1:])
	// Clear the vacated tail slot before the new frame lands: after the shift
	// it holds a stale (evicted) envelope, and zeroing it drops that reference
	// so the evicted frame's Payload slice is GC-eligible at once.
	r.frames[len(r.frames)-1] = eventEnvelope{}
	r.frames[len(r.frames)-1] = env
}

// after returns the ring's frames with seq > lastSeq, oldest first.
func (r *replayRing) after(lastSeq int64) []eventEnvelope {
	out := make([]eventEnvelope, 0, len(r.frames))
	for _, f := range r.frames {
		if f.Seq > lastSeq {
			out = append(out, f)
		}
	}
	return out
}

// rolledPast reports whether the ring no longer holds the frame the client
// needs next (lastSeq+1): it is empty, or its oldest frame is past the gap.
func (r *replayRing) rolledPast(lastSeq int64) bool {
	return len(r.frames) == 0 || r.frames[0].Seq > lastSeq+1
}

// eventBus fans server events out to per-thread WS subscribers. Queues are
// bounded (256); a slow subscriber is dropped, not blocked on — the
// recovery path is the snapshot + ring replay on reconnect (O16). Every
// drop is logged loudly (at most once per subscriber per drain, so a flood
// cannot drown the log). The bus also owns the per-thread seq counter and
// the replay ring: publish is the single point where a frame gets its seq
// and enters the ring.
//
// Wave 1B memory fixes: lastActivity records the most recent publish/connect
// per thread so sweepIdle can reclaim the per-thread rings of threads that
// have gone quiet (no subscribers, idle past maxIdle, and not flagged active
// by the caller). dropThread also clears the lastActivity entry so a
// swept/re-archived thread leaves nothing behind.
type eventBus struct {
	mu           sync.Mutex
	next         int
	subs         map[string]map[int]chan eventEnvelope
	drop         map[int]bool
	seqs         map[string]int64
	rings        map[string]*replayRing
	lastActivity map[string]time.Time
}

func newEventBus() *eventBus {
	return &eventBus{
		subs:         map[string]map[int]chan eventEnvelope{},
		drop:         map[int]bool{},
		seqs:         map[string]int64{},
		rings:        map[string]*replayRing{},
		lastActivity: map[string]time.Time{},
	}
}

// connect registers a subscriber and, under the same lock, reads the
// thread's current seq and the ring's replay frames for lastSeq — so a
// frame is either in the replay batch (published before) or in the live
// queue (published after), never both: no duplication, no loss. truncated
// is the O16 flag: the client's gap has rolled past the ring (or the
// server has no ring at all — a restart), so the snapshot must carry
// replay_truncated.
func (b *eventBus) connect(threadID string, lastSeq int64) (seq int64, frames []eventEnvelope, truncated bool, subID int, ch <-chan eventEnvelope) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	id := b.next
	if b.subs[threadID] == nil {
		b.subs[threadID] = map[int]chan eventEnvelope{}
	}
	out := make(chan eventEnvelope, 256)
	b.subs[threadID][id] = out
	ch = out
	b.lastActivity[threadID] = time.Now()
	seq = b.seqs[threadID]
	if r := b.rings[threadID]; r != nil {
		frames = r.after(lastSeq)
		truncated = lastSeq > 0 && r.rolledPast(lastSeq)
	} else {
		truncated = lastSeq > 0
	}
	return seq, frames, truncated, id, ch
}

func (b *eventBus) unsubscribe(threadID string, id int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if m := b.subs[threadID]; m != nil {
		delete(m, id)
		if len(m) == 0 {
			delete(b.subs, threadID)
		}
	}
	delete(b.drop, id)
}

// publish delivers to every subscriber of the thread. It never blocks: a
// full queue drops the event for that subscriber and logs once per drain.
// It is also the single point where a frame gets its per-thread seq and
// enters the replay ring (O16) — every published frame is replayable.
func (b *eventBus) publish(threadID string, env eventEnvelope) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seqs[threadID]++
	env.Seq = b.seqs[threadID]
	if b.rings[threadID] == nil {
		b.rings[threadID] = &replayRing{}
	}
	b.rings[threadID].push(env)
	b.lastActivity[threadID] = time.Now()
	for id, ch := range b.subs[threadID] {
		select {
		case ch <- env:
		default:
			if !b.drop[id] {
				b.drop[id] = true
				logf("ws event dropped: slow client on thread %s (kind %s); snapshot + replay on reconnect is the recovery path", threadID, env.Kind)
			}
		}
	}
}

// sweepIdle reclaims the per-thread replay rings (and their seq counters and
// lastActivity entries) for threads that have gone quiet: no subscribers
// (len(b.subs[tid]) == 0), not flagged active by isActive (when non-nil),
// and idle for at least maxIdle since their last publish/connect. It returns
// the number of rings reaped.
func (b *eventBus) sweepIdle(now time.Time, maxIdle time.Duration, isActive func(threadID string) bool) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	reaped := 0
	for tid, ring := range b.rings {
		if len(b.subs[tid]) > 0 {
			continue
		}
		if isActive != nil && isActive(tid) {
			continue
		}
		last, ok := b.lastActivity[tid]
		if !ok || now.Sub(last) < maxIdle {
			continue
		}
		_ = ring
		delete(b.rings, tid)
		delete(b.seqs, tid)
		delete(b.lastActivity, tid)
		reaped++
	}
	return reaped
}

// dropThread discards a thread's ring and seq (thread archive — replay is
// for the live, not the archive; an archived thread takes no new sessions,
// so nothing repopulates them).
func (b *eventBus) dropThread(threadID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.rings, threadID)
	delete(b.seqs, threadID)
	delete(b.lastActivity, threadID)
}

// logf is the package-level loud log (server-owned events go through
// Server.logf; bus-level events have no server pointer).
func logf(format string, args ...any) {
	log.Printf("workbench-server: "+format, args...)
}

// --- engine Event -> contract envelope mapping (approved design D) ----------

type payloadTextDelta struct {
	Delta string `json:"delta"`
}

type payloadToolStart struct {
	CallID      string `json:"call_id"`
	Tool        string `json:"tool"`
	ArgsExcerpt string `json:"args_excerpt"`
	StartedAt   string `json:"started_at"`
	// The policy contract's evidence linkage (Phase 3): present iff this
	// call is the approved outcome of a held decision.
	DecisionID string `json:"decision_id,omitempty"`
	// AutoReview is the harness's auto-review metadata for the call, when
	// the harness attached one (strictly display metadata; omitted when nil).
	AutoReview map[string]any `json:"auto_review,omitempty"`
}

type payloadPolicyDenied struct {
	CallID string `json:"call_id"`
	Tool   string `json:"tool"`
	Rule   string `json:"rule"`
	Reason string `json:"reason"`
}

type payloadHeldResolved struct {
	DecisionID   string                 `json:"decision_id"`
	Verdict      string                 `json:"verdict"`
	DecidedAt    string                 `json:"decided_at"`
	ModifiedArgs map[string]interface{} `json:"modified_args,omitempty"`
}

type toolEvidence struct {
	Summary string `json:"summary"`
	Command string `json:"command,omitempty"`
	Path    string `json:"path,omitempty"`
}

type payloadToolEnd struct {
	CallID        string       `json:"call_id"`
	Tool          string       `json:"tool"`
	OK            bool         `json:"ok"`
	ResultExcerpt string       `json:"result_excerpt"`
	Error         string       `json:"error,omitempty"`
	ExitCode      *int         `json:"exit_code,omitempty"`
	TimedOut      bool         `json:"timed_out,omitempty"`
	DurationMS    int64        `json:"duration_ms"`
	Evidence      toolEvidence `json:"evidence"`
	// Unrouted: a plugin harness performed this without asking or routing
	// it (D40 §6.2). Durable with the line, so a reload shows it too.
	Unrouted bool `json:"unrouted,omitempty"`
	// AutoReview is the harness's auto-review metadata for the call, when
	// the harness attached one (strictly display metadata; omitted when nil).
	AutoReview map[string]any `json:"auto_review,omitempty"`
}

type payloadHeldStep struct {
	CallID  string `json:"call_id"`
	Tool    string `json:"tool"`
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	// Policy contract's held_step extension (Phase 3): the pending decision
	// the operator acts on, the rule that fired, and the tier. Empty on the
	// engine backstop frame (a contract violation the product did not drive).
	DecisionID string `json:"decision_id,omitempty"`
	Rule       string `json:"rule,omitempty"`
	Tier       string `json:"tier,omitempty"`
	// AutoReview is the harness's auto-review metadata attached to this hold
	// (strictly display metadata; omitted when nil).
	AutoReview map[string]any `json:"auto_review,omitempty"`
	// LeaseOptions lists server-verified trust lease options eligible for this
	// held effect (Wave 3.7). Omitted when empty or ineligible.
	LeaseOptions []LeaseOption `json:"lease_options,omitempty"`
}

type doneEvidence struct {
	DiffRef    string `json:"diff_ref"`
	ToolCalls  int    `json:"tool_calls"`
	DurationMS int64  `json:"duration_ms"`
}

type payloadDone struct {
	OK       bool                  `json:"ok"`
	Content  string                `json:"content"`
	Error    string                `json:"error,omitempty"`
	Evidence doneEvidence          `json:"evidence"`
	Receipt  *storepkg.TurnReceipt `json:"receipt,omitempty"`
}

type payloadSessionStarted struct {
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
}

type payloadSessionStopped struct {
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`
}

// Phase 5 (task sub-agents): the parent stream's spawn/finish markers.
// P11 (D41) puts them on the child-task record's transitions instead of on the
// parent's blocked tool call: `task_spawned` now names the task_id the parent
// will query, and `task_finished` carries the record's terminal state.
// `task_state` is the in-between transition (queued → running), so the parent
// can see a child start without polling.
// The child's own lifecycle frames still run on the child's thread stream.
type payloadTaskSpawned struct {
	TaskID        string `json:"task_id"`
	ChildThreadID string `json:"child_thread_id"`
	Worktree      string `json:"worktree"`
	Branch        string `json:"branch"`
	State         string `json:"state"`
	SquadRole     string `json:"squad_role,omitempty"`
	HarnessID     string `json:"harness_id,omitempty"`
}

type payloadTaskState struct {
	TaskID        string `json:"task_id"`
	ChildThreadID string `json:"child_thread_id"`
	ChildSession  string `json:"child_session,omitempty"`
	State         string `json:"state"`
	Result        string `json:"result,omitempty"`
}

type payloadTaskFinished struct {
	TaskID        string   `json:"task_id"`
	ChildThreadID string   `json:"child_thread_id"`
	ChildSession  string   `json:"child_session"`
	Status        string   `json:"status"` // done | cancelled | failed
	CommitSHA     string   `json:"commit_sha,omitempty"`
	FilesChanged  []string `json:"files_changed,omitempty"`
}

type payloadSnapshot struct {
	Thread  Thread   `json:"thread"`
	Session *Session `json:"session"`
	// O16 (Phase 6, Task 6.3): true when the client's last_seq gap has
	// rolled past the replay ring (or the server has no ring — a restart),
	// so the transcript hole is real and the client renders the marker.
	// Absent = the replay filled the gap (or the client had no gap).
	ReplayTruncated bool `json:"replay_truncated,omitempty"`
}

const (
	excerptLimit       = 400  // approved design D
	failedExcerptLimit = 1200 // B7: keep trailing failure diagnostics for failed tool/check calls
)

func trimUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func trimUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func truncate(s string) string {
	if len(s) <= excerptLimit {
		return s
	}
	return trimUTF8Prefix(s, excerptLimit) + "…"
}

// truncateFailure preserves a bounded diagnostic excerpt for failed tool calls
// that retains the TRAILING output (where test failure lines and stack
// summaries live), while also keeping brief leading context.
func truncateFailure(s string) string {
	if len(s) <= failedExcerptLimit {
		return s
	}
	const sep = "\n…\n"
	const headKeep = 220
	tailKeep := failedExcerptLimit - headKeep - len(sep)
	return trimUTF8Prefix(s, headKeep) + sep + trimUTF8Suffix(s, tailKeep)
}

func truncateToolOutput(s string, ok bool) string {
	if !ok {
		return truncateFailure(s)
	}
	return truncate(s)
}

// sessionMapper turns engine §3.2 events into contract envelopes for one
// session (approved design D):
//   - call_id is a server-side per-session counter ("c1", "c2", ...). The
//     engine has no per-call id; tool execution is sequential (verified:
//     engine processor.go:1169 runs each round's calls in a plain loop), so
//     start→end pair by order,
//   - args/result excerpts truncated at 400 chars,
//   - tool_end.evidence is always present: structured where the call's args
//     allow (exec → command, write/edit/read → path), else summary only,
//   - done carries the contract's evidence {diff_ref, tool_calls,
//     duration_ms}; ok=false iff the run errored,
//   - held_step: the tiered policy (Phase 3) frames held_step /
//     policy_denied / held_resolved itself on the bus; the engine's paired
//     EventHeldStep for an effect the policy framed is suppressed here, and
//     only an unhandled frame (policy error, contract-violation hold) maps
//     to the backstop frame,
//   - an operator stop relabels the terminal error "session stopped by
//     operator" (approved design D).
type sessionMapper struct {
	bus      *eventBus
	threadID string
	session  Session
	started  time.Time
	host     *sessionHost
	// The session's policy (Phase 3): drives the decision linkage on
	// tool_start, the outcome fill on tool_end, and the suppression of the
	// engine's EventHeldStep for effects the policy already framed.
	policy *tieredPolicy
	// durable appends the tool frames to the durable event log (Task 9.3:
	// a reload rebuilds the turn's tool lines from the log, scoped to the
	// session). Nil where the log is not wanted.
	durable func(kind string, payload any)

	mu      sync.Mutex
	callSeq int
	// open call at a time (sequential execution): the current start's args
	// and timestamp, consumed by the matching end.
	openArgs       map[string]any
	openAt         time.Time
	openDecisionID string
	// Thought and the latest plan stay off the assistant message (D40:
	// thought_delta is folded in the UI, not transcript text). They are
	// flushed once, when the turn ends.
	thought strings.Builder
	plan    []harness.PlanEntry
	planSet bool
	// TurnReceipt evidence (Wave 3.7 PR 3): check/test tool calls recorded
	// with bounded raw output (pre-truncation) plus the turn-end receipt builder.
	checkCalls     []recordedCheckToolCall
	receiptBuilder func(checks storepkg.TurnReceiptChecks, elapsedMS int64) *storepkg.TurnReceipt
	receiptBuilt   bool
	receipt        *storepkg.TurnReceipt
	doneEmitted    bool
}

func newSessionMapper(bus *eventBus, ses Session, started time.Time, host *sessionHost, durable func(kind string, payload any)) *sessionMapper {
	return &sessionMapper{
		bus:      bus,
		threadID: ses.ThreadID,
		session:  ses,
		started:  started,
		host:     host,
		durable:  durable,
		openArgs: map[string]any{},
	}
}

// sink implements agent.EventSink. Sinks run on the session goroutine and
// must not block the loop — publish is non-blocking by construction.
func (m *sessionMapper) sink(e agent.Event) {
	sid := m.session.ID
	switch e.Kind {
	case agent.EventTextDelta:
		m.emit(sid, "text_delta", payloadTextDelta{Delta: e.Text})
	case agent.EventToolStart:
		m.mu.Lock()
		m.callSeq++
		callID := fmt.Sprintf("c%d", m.callSeq)
		args, _ := e.Args.(map[string]any)
		m.openArgs = args
		m.openAt = time.Now()
		var decID string
		if m.policy != nil {
			decID = m.policy.takeDecisionLink()
			m.openDecisionID = decID
		}
		m.mu.Unlock()
		var argsRaw []byte
		if e.Args != nil {
			argsRaw, _ = json.Marshal(e.Args)
		}
		m.emit(sid, "tool_start", payloadToolStart{
			CallID:      callID,
			Tool:        e.Tool,
			ArgsExcerpt: truncate(string(argsRaw)),
			StartedAt:   time.Now().UTC().Format(time.RFC3339),
			DecisionID:  decID,
		})
	case agent.EventToolEnd:
		m.mu.Lock()
		callID := fmt.Sprintf("c%d", m.callSeq) // sequential: the open call
		args := m.openArgs
		started := m.openAt
		decID := m.openDecisionID
		m.openArgs = map[string]any{}
		m.openDecisionID = ""
		m.mu.Unlock()
		te := m.toolEndPayload(e, callID, args, started)
		if decID != "" && m.policy != nil {
			// Evidence linkage (contract §3): the approved/modified effect
			// resolved; fill the decision record's outcome.
			m.policy.recordToolOutcome(decID, te.OK, te.Evidence.Summary)
		}
		res, _ := e.Result.(toolpkg.ToolResult)
		rawOut := res.Output
		if rawOut == "" {
			rawOut = res.Error
		}
		m.recordCheckCall(callID, e.Tool, te.Evidence.Command, te.OK, rawOut)
		m.emit(sid, "tool_end", te)
	case agent.EventHeldStep:
		// The engine emits a held_step for every deny it applies (denied
		// tier, rejected, expired). When the session's policy already framed
		// that effect (policy_denied, or held_step + held_resolved), the
		// engine's copy is suppressed to keep the contract's event sequence
		// exact (contract §4). An unhandled frame — a policy error or a
		// contract-violation hold — passes through as the loud backstop.
		if m.policy != nil {
			if args, ok := e.Args.(map[string]any); ok && m.policy.isHandled(e.Tool, args) {
				break
			}
		}
		m.emit(sid, "held_step", payloadHeldStep{
			CallID:  fmt.Sprintf("c%d", m.callSeq+1),
			Tool:    e.Tool,
			Verdict: "hold",
			Reason:  e.Summary,
		})
	case agent.EventPlan:
		// The engine's plan event carries the todo tool's current plan
		// ([]agent.PlanEntry). Surface it as the harness plan frame the UI
		// already renders, and record it on the mapper so persistTurnAside
		// writes the latest plan into the durable log (a reload folds it).
		entries := planEntriesFromEvent(e)
		if len(entries) > 0 {
			m.setPlan(entries)
			m.emit(sid, "plan", payloadPlan{Entries: entries})
		}
	case agent.EventDone:
		errText := e.Err
		if errText != "" && m.host != nil && m.host.isStopped() {
			// Approved design D: an operator stop reads as an operator stop
			// on the wire, not as the engine's cancellation text.
			errText = "session stopped by operator"
		}
		receipt := m.finalizeReceipt()
		m.mu.Lock()
		m.doneEmitted = true
		callCount := m.callSeq
		m.mu.Unlock()
		m.emit(sid, "done", payloadDone{
			OK:      errText == "",
			Content: e.Final,
			Error:   errText,
			Evidence: doneEvidence{
				DiffRef:    "thread:" + m.threadID,
				ToolCalls:  callCount,
				DurationMS: time.Since(m.started).Milliseconds(),
			},
			Receipt: receipt,
		})
	}
}

// planEntriesFromEvent maps the engine's plan event (carrying
// []agent.PlanEntry in Args) onto the harness plan-entry shape the UI
// renders. An absent or unrecognized payload yields no entries — the sink
// then skips the event, never a blank plan.
func planEntriesFromEvent(e agent.Event) []harness.PlanEntry {
	entries, ok := e.Args.([]agent.PlanEntry)
	if !ok {
		return nil
	}
	out := make([]harness.PlanEntry, 0, len(entries))
	for _, en := range entries {
		out = append(out, harness.PlanEntry{Content: en.Content, Status: en.Status})
	}
	return out
}

// toolEndPayload derives ok/excerpt/evidence from the tool result. The
// engine's result is toolpkg.ToolResult{Output, Error} — the single shape
// every tool returns — so ok is exact (Error == "") and the evidence is
// structured from the call's own args (approved design D).
func (m *sessionMapper) toolEndPayload(e agent.Event, callID string, args map[string]any, started time.Time) payloadToolEnd {
	res, _ := e.Result.(toolpkg.ToolResult)
	out := res.Output
	if out == "" {
		out = res.Error
	}
	ok := res.Error == ""
	excerpt := truncateToolOutput(out, ok)
	errText := ""
	if res.Error != "" {
		// Preserve res.Error separately so stdout/footer never hides real
		// failure diagnostics (timeouts, cancellations, spawn errors).
		errText = truncateFailure(res.Error)
	}
	var exitCode *int
	var timedOut bool
	if isHostExecTool(e.Tool) && res.Output != "" {
		// Parse host_exec JSON before truncation so exitCode/timedOut survive
		// large stdout payloads.
		if ec, to, _, parsed := parseHostExecMeta(res.Output); parsed {
			exitCode = ec
			timedOut = to
		}
	}
	ev := toolEvidence{Summary: excerpt}
	argStr := func(k string) string {
		if args == nil {
			return ""
		}
		if v, ok := args[k]; ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
		return ""
	}
	switch e.Tool {
	case "exec":
		ev.Command = argStr("command")
	case "write", "edit", "read":
		ev.Path = argStr("path")
	}
	return payloadToolEnd{
		CallID:        callID,
		Tool:          e.Tool,
		OK:            ok,
		ResultExcerpt: excerpt,
		Error:         errText,
		ExitCode:      exitCode,
		TimedOut:      timedOut,
		DurationMS:    time.Since(started).Milliseconds(),
		Evidence:      ev,
	}
}

// nextCallID is the call id the next tool_start will take, without
// consuming it (the policy's held_step / policy_denied frames reference it).
// Callers run on the session goroutine.
func (m *sessionMapper) nextCallID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fmt.Sprintf("c%d", m.callSeq+1)
}

func (m *sessionMapper) addThought(delta string) {
	m.mu.Lock()
	m.thought.WriteString(delta)
	m.mu.Unlock()
}

func (m *sessionMapper) setPlan(entries []harness.PlanEntry) {
	m.mu.Lock()
	m.plan = append([]harness.PlanEntry(nil), entries...)
	m.planSet = true
	m.mu.Unlock()
}

// aside is the turn's thought text and its latest plan. The plan's ok is
// false when the harness never sent one.
func (m *sessionMapper) aside() (text string, plan []harness.PlanEntry, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.thought.String(), append([]harness.PlanEntry(nil), m.plan...), m.planSet
}

func (m *sessionMapper) recordCheckCall(callID, tool, command string, ok bool, output string) {
	if !isCheckToolName(tool) || !isCheckCommand(command) {
		return
	}
	outputTruncated := hasExecTruncationMarker(output)
	if len(output) > turnReceiptMaxCheckOutputLen {
		// Keep tail so test-runner summaries at the end are preserved, and
		// flag truncation so parsers never assume complete line-by-line output.
		output = trimUTF8Suffix(output, turnReceiptMaxCheckOutputLen)
		outputTruncated = true
	}
	m.mu.Lock()
	m.checkCalls = append(m.checkCalls, recordedCheckToolCall{
		callID:          callID,
		tool:            tool,
		command:         command,
		ok:              ok,
		output:          output,
		outputTruncated: outputTruncated,
	})
	m.mu.Unlock()
}

func (m *sessionMapper) setReceiptBuilder(fn func(checks storepkg.TurnReceiptChecks, elapsedMS int64) *storepkg.TurnReceipt) {
	m.mu.Lock()
	m.receiptBuilder = fn
	m.mu.Unlock()
}

func (m *sessionMapper) finalizeReceipt() *storepkg.TurnReceipt {
	m.mu.Lock()
	if m.receiptBuilt {
		r := m.receipt
		m.mu.Unlock()
		return r
	}
	builder := m.receiptBuilder
	calls := append([]recordedCheckToolCall(nil), m.checkCalls...)
	elapsed := time.Since(m.started).Milliseconds()
	m.mu.Unlock()

	if builder == nil {
		return nil
	}
	checks := summarizeTurnChecks(calls)
	r := builder(checks, elapsed)

	m.mu.Lock()
	if !m.receiptBuilt {
		m.receipt = r
		m.receiptBuilt = true
	}
	out := m.receipt
	m.mu.Unlock()
	return out
}

func (m *sessionMapper) wasDoneEmitted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.doneEmitted
}

func (m *sessionMapper) emit(sessionID, kind string, payload any) {
	env, err := mustEnvelope(m.threadID, &sessionID, kind, payload)
	if err != nil {
		// A marshal failure on a known payload is a server bug: loud, never
		// a silently missing event.
		logf("event marshal failed (kind %s): %v", kind, err)
		return
	}
	// Task 9.3: tool activity is also durable — a reload rebuilds the
	// turn's tool lines from the event log (scoped to the session), not
	// the 512-frame ring. Persist BEFORE publishing on the WS bus so any
	// client/test waking on tool_start/tool_end observes the committed row.
	if m.durable != nil && (kind == "tool_start" || kind == "tool_end") {
		m.durable(kind, payload)
	}
	m.bus.publish(m.threadID, env)
}

// emitThreadEvent emits a thread-scoped envelope (snapshot: session_id null;
// session_started/session_stopped carry the session id per the contract).
func (s *Server) emitThreadEvent(threadID string, sessionID *string, kind string, payload any) {
	env, err := mustEnvelope(threadID, sessionID, kind, payload)
	if err != nil {
		logf("event marshal failed (kind %s): %v", kind, err)
		return
	}
	s.events.publish(threadID, env)
}
