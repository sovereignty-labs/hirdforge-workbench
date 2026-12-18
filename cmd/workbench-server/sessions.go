package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// Session limits for an interactive coding turn on a local reasoning lane.
// The k8s one-shot shell used 30 rounds, 120s, and 20 messages. Twenty
// messages drops the task after a few tool rounds (compaction starts at
// 80% of the budget). 120s cuts a thinking lane off mid-reply. The tool
// round cap is 200 by default and is operator-tunable through
// HIRDFORGE_WORKBENCH_MAX_TOOL_ROUNDS (1..500): a real multi-file turn on
// the 262K local lanes — read, edit, build, test, fix, commit, PR — runs
// past 100 rounds, and the cap is a runaway-loop guard, not a budget to
// squeeze. 160 messages and 10 minutes let a turn finish.
const (
	sessionMaxToolRounds = 200
	// sessionMaxToolRoundsBound is the widest cap an operator may ask for:
	// past it a turn is almost certainly stuck, and the server refuses to
	// start rather than run an unbounded loop.
	sessionMaxToolRoundsBound = 500
	sessionInferenceTimeout   = 600
	sessionMaxContext         = 160
	// sessionMaxContextChars is the size budget for a turn's conversation
	// (about 150k tokens). It is a first line only: endpoints differ, so the
	// loop also shrinks and retries when a provider rejects a prompt as too
	// long — which is what protects the 128K-context lanes (dense2) whatever
	// this says.
	sessionMaxContextChars     = 600_000
	sessionMaxCompletionTokens = 8192
)

// workbenchSoul is who the session is. The procedure is "none" and the
// completion gate is "none". The model template (loaded per turn) says a
// tool call is how the agent sees the worktree. This says when a turn ends:
// only after the request is resolved, and a sentence about the next step
// is never the end. Edits land in the worktree. A pull request URL is not
// invented. When the operator asks to push the branch or open a pull
// request, the agent calls push-branch or open-pull-request. Shell git
// push stays forbidden.
const workbenchSoul = `You are the Hirdforge Workbench coding agent in this thread's git worktree.

Keep going until the operator's request is resolved. End the turn only then, with what you changed or what you found. If you say what you are about to do, call the tool in that same message. "Now I will…", "Next I will…", and "I will…" are not answers. One short sentence before a tool call is fine. The call has to be there.

When a tool fails or surprises you, read the result and take the next step. Do not stop to announce it. If the operator says resume, continue, or try again, pick up the unfinished step and finish it. A report headed WHY, DONE, and REMAINING is not that finish: do the open edit instead of writing the report again.

Do not invent a pull request, a PR URL, or a FAILED/NOOP/QUESTION marker. Do not push or write to a remote from the shell. When the operator asks to push the branch without opening a pull request, call push-branch. When the operator asks for a pull request, call open-pull-request. Both push this branch without force; open-pull-request also opens the pull request and returns its URL. If either says the worktree has uncommitted changes, commit them and call it again. Do not tell the operator to push or open it themselves.`

type startSessionRequest struct {
	Task          string `json:"task"`
	ModelOverride string `json:"model_override"`
	// Session mode (policy contract §6, §7): unmanaged | standard | managed.
	// Empty = the thread's access_mode selector (Task 9.3: the alias rides
	// the turn path). Immutable for the session's lifetime — a change
	// applies to the NEXT turn (PATCH /threads/{id}), never mid-flight.
	Mode string `json:"mode"`
}

// turnOverride is a per-turn harness/model override (cross-model loop
// review). It never touches the thread row: the model rides the start
// context into resolveModel; the harness rides pendingTurnHarness from the
// start call into launchSession, then sessionHarnessOverride to runSession.
// Either half may be empty (= the thread's own).
type turnOverride struct {
	harness string
	model   string
}

type turnOverrideCtxKey struct{}

func withTurnOverride(ctx context.Context, o turnOverride) context.Context {
	if o.harness == "" && o.model == "" {
		return ctx
	}
	return context.WithValue(ctx, turnOverrideCtxKey{}, o)
}

func turnOverrideFrom(ctx context.Context) turnOverride {
	o, _ := ctx.Value(turnOverrideCtxKey{}).(turnOverride)
	return o
}

// A pending harness override is keyed by thread and matched on the turn's
// task text, so an operator turn racing a loop's review start can never
// pick it up. launchSession moves it to sessionHarnessOverride (keyed by
// session id); runSession drops that on every exit path.
type pendingHarnessKey struct{ threadID, task string }

var (
	pendingTurnHarness     sync.Map // pendingHarnessKey -> harness id
	sessionHarnessOverride sync.Map // session id -> harness id
)

func setPendingTurnHarness(threadID, task, harnessID string) {
	if harnessID != "" {
		pendingTurnHarness.Store(pendingHarnessKey{threadID, task}, harnessID)
	}
}

func clearPendingTurnHarness(threadID, task string) {
	pendingTurnHarness.Delete(pendingHarnessKey{threadID, task})
}

// harnessForSession is the harness a session's turn runs on: the per-turn
// override when one was bound at launch, else the thread's own.
func (s *Server) harnessForSession(ses Session) (harness.Harness, bool, error) {
	if v, ok := sessionHarnessOverride.Load(ses.ID); ok {
		id := v.(string)
		h, ok := s.harnesses[id]
		if !ok {
			return nil, true, errConflict("review harness " + id + " is not installed")
		}
		return h, true, nil
	}
	h, err := s.harnessFor(ses.ThreadID)
	return h, false, err
}

// sessionHost is one running in-process session (approved design: sessions
// are goroutines — D36.4, no subprocess, no RPC). stopped/done are guarded
// by mu so a stop racing the terminal transition is decided exactly once.
type sessionHost struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	stopped bool
	done    bool
	// steers are follow-ups typed while this turn runs. The session
	// goroutine drains them between model calls. They are not recorded
	// until that drain, so a follow-up turn does not write them twice.
	steers []string
	// P17 (D47): optional continuation prompt scheduled by worktree_handoff
	// to run as the next turn in the newly created isolated worktree.
	handoffPrompt string
	// steerCh is signalled (buffered 1) whenever a mode='steer' follow-up is
	// enqueued or promoted so ACP harnesses wake immediately to inject it.
	steerCh chan struct{}
	// voiceCh is signalled (buffered 1) when a voice_call follow-up is
	// enqueued while this turn runs (Wave 2B): the drain carries the
	// brevity hint to the spoken steer lines.
	voiceCh chan struct{}
	// P16 (D46): closed once the session has released its running slot and
	// settled its Session/Thread/Turn rows, so thread_wait and restart wake cleanly.
	settled    chan struct{}
	settleOnce sync.Once
	// Wave 3.7 (trust leases): immutable operator and harness identity bound to
	// this session at launch time.
	operatorID string
	harnessID  string
}

func (h *sessionHost) notifySteer() {
	if h == nil || h.steerCh == nil {
		return
	}
	h.mu.Lock()
	active := !h.done && !h.stopped
	h.mu.Unlock()
	if !active {
		return
	}
	select {
	case h.steerCh <- struct{}{}:
	default:
	}
}

func (h *sessionHost) steerNotify() <-chan struct{} {
	if h == nil {
		return nil
	}
	return h.steerCh
}

// voiceNotify flags a voice_call follow-up for this turn and wakes the
// driver to drain it (Wave 2B).
func (h *sessionHost) voiceNotify() {
	if h == nil || h.voiceCh == nil {
		return
	}
	h.mu.Lock()
	active := !h.done && !h.stopped
	h.mu.Unlock()
	if !active {
		return
	}
	select {
	case h.voiceCh <- struct{}{}:
	default:
	}
}

func (h *sessionHost) markSettled() {
	if h == nil || h.settled == nil {
		return
	}
	h.settleOnce.Do(func() { close(h.settled) })
}

// stop cancels the session goroutine unless it already reached its terminal
// transition. ok=false means "too late: the session is finished".
func (h *sessionHost) stop() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done {
		return false
	}
	h.stopped = true
	h.cancel()
	return true
}

// close records the terminal transition, returns any follow-ups that never
// reached a model call, and reports whether the operator stopped the turn.
// A stopped turn drops those lines. pushSteer after close returns false.
func (h *sessionHost) setHandoffContinuation(prompt string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done || h.stopped {
		return
	}
	h.handoffPrompt = strings.TrimSpace(prompt)
}

func (h *sessionHost) close() (steers []string, stoppedByOperator bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.done = true
	steers = h.steers
	h.steers = nil
	if h.handoffPrompt != "" {
		steers = append([]string{h.handoffPrompt}, steers...)
		h.handoffPrompt = ""
	}
	return steers, h.stopped
}

// isActive reports whether this session host is still accepting follow-ups.
func (h *sessionHost) isActive() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.done && !h.stopped
}

// pushSteer is the legacy in-memory steer channel retained only for unit tests
// and handoff continuation prompts. Live user/interop steers use the durable
// SQLite queued_messages table (D49) drained via consumeSteers.
func (h *sessionHost) pushSteer(text string) bool {
	h.mu.Lock()
	if h.done || h.stopped || strings.TrimSpace(text) == "" {
		h.mu.Unlock()
		return false
	}
	h.steers = append(h.steers, text)
	ch := h.steerCh
	h.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return true
}

// drainSteers takes the queued follow-ups. The session goroutine is the
// only caller; pushSteer may run alongside it.
func (h *sessionHost) drainSteers() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.steers
	h.steers = nil
	return out
}

// isStopped reports whether the operator has requested a stop. stop() sets
// the flag synchronously before cancelling, so by the time the processor's
// terminal events reach the sink the answer is exact.
func (h *sessionHost) isStopped() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stopped
}

// startSession implements POST /api/v1/threads/{thread_id}/sessions → 202
// (contract): the session runs asynchronously; its progress is the WS event
// stream, not the response.
//
// Task 9.3: the compatibility alias — it is POST .../messages with
// text=task, the same startTurn path (one behavior, not two); the request's
// model_override/mode ride as turn overrides. New UI uses the messages
// endpoint; this one stays for existing clients.
func (s *Server) startSession(ctx context.Context, threadID string, req startSessionRequest) (Session, error) {
	return s.startTurn(ctx, threadID, req.Task, req.ModelOverride, req.Mode, nil)
}

// launchSession records the session row, takes the running slot, and
// starts the session goroutine. Shared by REST starts, child spawns, and
// turn messages — one launch path, no parallel behavior to drift. Guards
// (archived, no worktree, missing worktree, running slot) live here so all
// callers share them; the callers own only their request validation
// (task/mode/model/inference config). turnID is the conversation turn this
// session executes ("" for the legacy session-start and child paths);
// history is the prior transcript the loop must see (Task 9.3: turn N sees
// turns 1..N-1).
func (s *Server) launchSession(threadID string, ses Session, turnID string, history []agent.Message, env turnEnv) (Session, error) {
	// Reserve a sessionWG slot BEFORE any row is created: the closing check
	// and the Add are atomic under hostMu, so drainSessions (which sets
	// sessionsClosing under the same lock before Wait) can never race Add
	// against Wait, and a refused launch leaves no session row behind. Every
	// path that does not hand the slot to the goroutine releases it.
	s.hostMu.Lock()
	if s.sessionsClosing {
		s.hostMu.Unlock()
		return Session{}, errConflict("server is shutting down: no new sessions")
	}
	// A git write (merge, commit, child apply) in flight on this thread's
	// worktree: refuse before any row is created or slot reserved.
	if op := s.gitBusy[threadID]; op != "" {
		s.hostMu.Unlock()
		return Session{}, errConflict("thread " + threadID + " has a git operation in progress (" + op + "): wait for it to finish before starting a turn")
	}
	s.sessionWG.Add(1)
	// Until the host is registered (addHost) a git op must not see the thread
	// as idle: count this launch so acquireGitBusy refuses meanwhile.
	s.launching[threadID]++
	s.hostMu.Unlock()
	handedOff := false
	launchDone := false
	endLaunch := func() {
		if launchDone {
			return
		}
		launchDone = true
		s.hostMu.Lock()
		if s.launching[threadID] <= 1 {
			delete(s.launching, threadID)
		} else {
			s.launching[threadID]--
		}
		s.hostMu.Unlock()
	}
	defer endLaunch()
	defer func() {
		if !handedOff {
			s.sessionWG.Done()
		}
	}()

	th, ok := s.store.GetThread(threadID)
	if !ok {
		return Session{}, errNotFound("thread " + threadID)
	}
	if th.ArchivedAt != nil {
		return Session{}, errConflict("thread " + threadID + " is archived: no new sessions")
	}
	if th.WorktreePath == "" {
		return Session{}, errConflict("thread " + threadID + " has no worktree (non-git project): no sessions")
	}
	// A worktree the operator deleted since create is a loud 409, never a
	// session that silently runs against a missing directory.
	if _, err := os.Stat(th.WorktreePath); err != nil {
		s.event("session.start_rejected", eventRefs{threadID: threadID}, map[string]any{"worktree": th.WorktreePath})
		return Session{}, errConflict("thread " + threadID + " worktree missing: " + th.WorktreePath)
	}
	// One running session per thread (contract): 409 naming the running one.
	if runningID, live := s.runningSession(threadID); live {
		return Session{}, errConflict("thread " + threadID + " already has a running session " + runningID)
	}
	created, err := s.store.CreateSession(ses)
	if err != nil {
		return Session{}, err
	}
	// Recursion guard: stamp the session's provenance before its goroutine
	// exists, so no terminal event can precede the stamp. runSession drops it.
	s.setSessionOrigin(created.ID, env.origin)
	sessionHarnessID := env.harnessID
	if v, ok := pendingTurnHarness.LoadAndDelete(pendingHarnessKey{threadID, ses.Task}); ok {
		sessionHarnessID = v.(string)
		sessionHarnessOverride.Store(created.ID, sessionHarnessID)
	}
	if sessionHarnessID == "" {
		sessionHarnessID = th.HarnessID
	}
	if sessionHarnessID == "" {
		sessionHarnessID = harness.NativeID
	}
	sessionOperatorID := strings.TrimSpace(env.operatorID)
	if sessionOperatorID == "" {
		sessionOperatorID = s.resolveSessionOperatorID(context.Background(), env.origin)
	}
	// Outlives the request but not the server: derived from sessionsCtx so
	// drainSessions cancels a launch caught between the sessionWG.Add and addHost.
	parentCtx := s.sessionsCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	runCtx, cancel := context.WithCancel(parentCtx)
	host := &sessionHost{
		ctx:        runCtx,
		cancel:     cancel,
		steerCh:    make(chan struct{}, 1),
		voiceCh:    make(chan struct{}, 1),
		settled:    make(chan struct{}),
		operatorID: sessionOperatorID,
		harnessID:  sessionHarnessID,
	}
	s.addHost(threadID, created.ID, host)
	endLaunch() // the running slot now guards the thread

	if err := s.store.SetThreadSession(threadID, SessionSummary{
		ID: created.ID, Status: "running", StartedAt: created.StartedAt, Model: created.Model,
	}); err != nil {
		s.hostMu.Lock()
		delete(s.runningByThread, threadID)
		delete(s.hosts, created.ID)
		s.hostMu.Unlock()
		s.dropSessionOrigin(created.ID)
		sessionHarnessOverride.Delete(created.ID)
		s.event("session.start_rolled_back", eventRefs{threadID: threadID, sessionID: created.ID},
			map[string]any{"error": err.Error()})
		return Session{}, err
	}

	sid := created.ID
	s.emitThreadEvent(threadID, &sid, "session_started", payloadSessionStarted{SessionID: sid, Model: created.Model})
	if th.LaunchedByThreadID != nil && *th.LaunchedByThreadID != "" {
		s.emitThreadEvent(*th.LaunchedByThreadID, nil, "subagent.updated", map[string]any{
			"thread_id":  th.ID,
			"project_id": th.ProjectID,
			"status":     "running",
		})
	}
	s.event("session.started", eventRefs{threadID: threadID, sessionID: created.ID},
		map[string]any{"model": created.Model})

	mapper := newSessionMapper(s.events, created, time.Now(), host,
		func(kind string, payload any) {
			s.durableToolEvent(created.ThreadID, created.ID, kind, payload)
		})
	// Phase 3 (policy contract): the tiered policy replaces PassThrough.
	// One per session, built from the session's mode and its worktree root;
	// it frames held_step / policy_denied / held_resolved on the thread
	// stream (the product owns the bus) and blocks inside Decide until the
	// operator decides or the session's ctx cancels.
	policy := newTieredPolicy(s.decisions, created.ThreadID, created.ID, created.Mode, th.WorktreePath,
		func(kind string, payload any) { mapper.emit(created.ID, kind, payload) },
		mapper.nextCallID,
		func(kind string, payload map[string]any) {
			// The session's automation provenance (if any) rides every
			// policy event, decision.held included.
			s.event(kind, eventRefs{threadID: created.ThreadID, sessionID: created.ID},
				s.sessionOrigin(created.ID).stamp(payload))
		})
	policy.setArtifactsDir(s.artifactsDir(created.ThreadID))
	policy.setOpsdConfigured(strings.TrimSpace(s.cfg.OpsdSocket) != "")
	companions := s.syncThreadCompanions(host.ctx, th)
	policy.setCompanionRoots(companions)
	policy.setSameProjectCheck(func(targetThreadID string) bool {
		if targetThreadID == "" || targetThreadID == created.ThreadID {
			return true
		}
		// Resolve a tomte_* target to its backing thread so same-project
		// sends addressed by Tomte ID are not needlessly held.
		target, ok := s.store.GetThread(s.resolveThreadSendTarget(targetThreadID))
		return ok && target.ProjectID == th.ProjectID
	})
	// A Tomte's scope follows its lineage: a thread the Tomte launched, forked,
	// promoted or spawned (transitively) is the Tomte acting through a deputy,
	// so it carries the same boundary.
	if tm, ok := s.tomteForThreadAncestry(created.ThreadID); ok {
		policy.setTomteScope(s.tomtePolicyScopeFor(tm))
	}
	// Wave 3.7: bind Worktree Trust Leases to this session's exact operator,
	// harness, access mode, and canonical exclusive worktree.
	policy.setTrustLeaseContext(
		s.leases,
		sessionOperatorID,
		sessionHarnessID,
		s.isConfinedExecRunner(sessionHarnessID),
		s.store.GetThread,
		func(tool, rule string, args map[string]any) []LeaseOption {
			curTh, ok := s.store.GetThread(created.ThreadID)
			if !ok {
				return nil
			}
			return s.eligibleLeaseOptionsForEffect(curTh, sessionHarnessID, created.Mode, tool, rule, args)
		},
	)
	mapper.policy = policy
	// Wave 2B (voice call): flag the running turn so a voice_call steer
	// enqueued onto it carries its brevity hint to the next model call.
	if env.voiceCall {
		s.voiceCalls.set(created.ID)
	}
	// Wave B9 (subagent_wake.go): the held-transition [Subagent Wake] push.
	// When this session's policy registers a held step on a child thread,
	// wake its parent instead of letting the orchestrator discover the held
	// worker by polling thread_list. Dedupe is per decision id.
	policy.onHold = s.notifyParentOfHeldDecision
	policy.dropHold = s.dropHoldWakeKey
	handedOff = true
	go func() {
		defer s.sessionWG.Done() // after runSession's last store/event write
		s.runSession(host, created, th.WorktreePath, companions, mapper, policy, turnID, history, env)
	}()
	return created, nil
}

// startChildSession starts a child session on a child thread (Phase 5,
// Task 5.1): the task tool's spawn path, not REST. The child inherits the
// session-start precedence (or squad-role thread selectors) and the thread's
// default mode; Child=true so its registry never carries task (structural
// depth 1). When modelPrompt is non-empty, runSession delivers it as
// TurnSpec.Prompt while Session.Task keeps the concise caller prompt.
//
// It also returns the resolved endpoint: P11's child-task record carries the
// model *and* the endpoint that ran the child (D41 §5's evidence rule), and
// the only honest place to read that is where it was resolved.
//
// maxToolRounds (H1-B) is the resolved squad role's optional per-turn
// tool-round cap: 0 keeps the server default (s.cfg.MaxToolRounds).
func (s *Server) startChildSession(ctx context.Context, childThreadID, prompt, mode, modelPrompt string, maxToolRounds int) (Session, resolvedEndpoint, error) {
	th, ok := s.store.GetThread(childThreadID)
	if !ok {
		return Session{}, resolvedEndpoint{}, errNotFound("thread " + childThreadID)
	}
	// The child runs with the child thread's selectors (Task 9.4): the
	// endpoint and effort resolve exactly as a turn's do. External harnesses
	// that use their own provider API don't require a LiteLLM endpoint.
	var ep resolvedEndpoint
	if s.harnessUsesEndpoint(th.HarnessID) {
		var err error
		ep, err = s.resolveEndpointForThread(th)
		if err != nil {
			return Session{}, resolvedEndpoint{}, err
		}
	}
	model, err := s.resolveModel(ctx, "", th, &ep)
	if err != nil {
		return Session{}, resolvedEndpoint{}, err
	}
	effort := ""
	if th.Effort != nil {
		effort = *th.Effort
	}
	// P11 §5 (D41): inherit the parent's policy mode (parent session mode
	// if supplied, else the child thread's inherited access_mode, else
	// standard).
	if mode == "" {
		mode = th.AccessMode
	}
	if mode == "" {
		mode = modeStandard
	}
	if !s.pluginModeAllowed(th.HarnessID, mode) {
		return Session{}, resolvedEndpoint{}, errNeedsSandbox(th.HarnessID, mode)
	}
	ses := Session{ThreadID: childThreadID, Status: "running", Task: prompt, Child: true, Model: model, Mode: mode}
	created, err := s.launchSession(childThreadID, ses, "", nil, turnEnv{
		endpoint:      ep,
		effort:        effort,
		origin:        automationOriginFrom(ctx),
		prompt:        modelPrompt,
		maxToolRounds: maxToolRounds,
	})
	if err != nil {
		return Session{}, resolvedEndpoint{}, err
	}
	return created, ep, nil
}

// resolveModel implements the contract's model precedence: session start
// model_override > thread model_override > project default_model > server
// config default. Every candidate must be allowed (Task 9.4: the env model
// list when set, else the endpoint's probed list); an unknown name is a 400
// naming the list (never a silent fallback).
func (s *Server) resolveModel(ctx context.Context, reqOverride string, th Thread, ep *resolvedEndpoint) (string, error) {
	// A per-turn override (cross-model loop review) validates against the
	// override harness, and replaces the thread's own selectors; the thread
	// row is never written.
	if ov := turnOverrideFrom(ctx); ov.harness != "" || ov.model != "" {
		if ov.harness != "" && ov.harness != th.HarnessID {
			th.HarnessID = ov.harness
			if ov.model == "" {
				th.ModelOverride = nil // the thread's model belongs to its own harness
			}
		}
		if ov.model != "" {
			reqOverride = ov.model
		}
	}
	candidates := []string{reqOverride}
	if th.ModelOverride != nil {
		candidates = append(candidates, *th.ModelOverride)
	}
	usesEndpoint := s.harnessUsesEndpoint(th.HarnessID)
	if usesEndpoint {
		proj, _ := s.store.GetProject(th.ProjectID)
		if proj.DefaultModel != "" {
			candidates = append(candidates, proj.DefaultModel)
		}
		candidates = append(candidates, s.cfg.DefaultModel)
		// Fresh installs (the FirstRunWizard posture) never set
		// HIRDFORGE_WORKBENCH_MODEL: the endpoints live in SQLite and the
		// probe is the model list. When no explicit override, project default,
		// or server default is configured, fall back to the resolved
		// endpoint's known models (then the store's default endpoint's models)
		// so a chat turn works out-of-the-box without any dropdown clicking.
		candidates = append(candidates, s.fallbackModelCandidates(ctx, th, ep)...)
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if err := s.acceptModel(ctx, c, th, ep); err != nil {
			return "", err
		}
		return c, nil
	}
	if !usesEndpoint {
		// External provider-backed harnesses (Antigravity, Claude Code) pick
		// their own default model when no explicit override is set.
		return "", nil
	}
	return "", errInvalid("no model configured: set " + envDefaultModel +
		", pass model_override, or pick a model in Settings -> Endpoints (an endpoint with a known model list resolves automatically)")
}

// fallbackModelCandidates orders the store-derived model fallbacks behind the
// explicit overrides and project/server defaults: the resolved endpoint's own
// known models when an endpoint row was resolved, else the store's default
// endpoint (the migrated "default" row, or the first live endpoint). The
// endpoint's known models are the probe cache when the env model list is empty;
// when the env list is set it is the allowed list and the endpoint contributes
// nothing of its own. Every candidate is re-validated by acceptModel in the
// resolveModel loop — this only orders.
func (s *Server) fallbackModelCandidates(ctx context.Context, th Thread, ep *resolvedEndpoint) []string {
	if len(s.cfg.Models) > 0 {
		return nil
	}
	var out []string
	if ep != nil && ep.ID != "" {
		if models := s.endpointKnownModels(ep.BaseURL); len(models) > 0 {
			if best := pickBestChatModel(models); best != "" {
				out = append(out, best)
			}
		}
		return out
	}
	if alt := s.defaultEndpointForFallback(); alt != nil {
		if models := s.endpointKnownModels(alt.BaseURL); len(models) > 0 {
			if best := pickBestChatModel(models); best != "" {
				out = append(out, best)
			}
		}
	}
	return out
}

// endpointKnownModels is the endpoint's model list: the probe cache when one
// exists (success), else the server's allowed env list as the last-resort
// source (an unprobed endpoint still runs models the env names).
func (s *Server) endpointKnownModels(baseURL string) []string {
	if r, ok := s.lastProbe(baseURL); ok && r.Err == "" {
		return r.Models
	}
	return s.cfg.Models
}

// defaultEndpointForFallback selects the best live fallback endpoint:
//  1. A healthy, usable endpoint named "default" (case-insensitive).
//  2. The most recently probed healthy, usable endpoint (first healthy usable
//     endpoint if probe timestamps tie).
//  3. Fallback (only when no healthy usable endpoint exists): the live
//     "default" row (case-insensitive), else the first live endpoint, so
//     unprobed manual endpoints or error paths still surface clear diagnostics.
func (s *Server) defaultEndpointForFallback() *storepkg.InferenceEndpoint {
	if healthy := s.preferredHealthyEndpoint(); healthy != nil {
		return healthy
	}
	var first *storepkg.InferenceEndpoint
	for _, e := range s.store.ListEndpoints() {
		if e.ArchivedAt != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(e.Name), defaultEndpointName) {
			e := e
			return &e
		}
		if first == nil {
			e := e
			first = &e
		}
	}
	return first
}

// runSession is the session goroutine: it hosts one pkg/agent conversation
// processor in-process (workspace = the thread's worktree) and records the
// terminal outcome. The done event was already emitted by the processor's
// guaranteed final event (design D); here the record closes and the
// session_stopped frame carries the reason the contract distinguishes.
// applyTomteSoul prepends a Tomte's standing context (its soul, role,
// autonomy and gate reminder; tomtePromptPrefix) to the harness-bound prompt of
// a Tomte's thread, so every round and Talk turn embodies it. Only
// TurnSpec.Prompt changes: Session.Task and the durable transcript keep the
// operator's own words, and a native thread's history is rebuilt from that
// transcript, so the prefix is sent once per turn and never accumulates.
//
// A plugin (ACP) harness keeps its own memory of the conversation: on a
// resumed session it already holds the prefix from the first turn, so it is
// not repeated (that would double-inject, growing the context every turn).
// Threads that are not a Tomte's get "" and are untouched.
func (s *Server) applyTomteSoul(spec *harness.TurnSpec, native bool) {
	if spec.Child || (!native && spec.ResumeRef != "") {
		return
	}
	prefix := s.tomtePromptPrefix(spec.ThreadID)
	if prefix == "" {
		return
	}
	spec.Prompt = prefix + "\n\n" + spec.Prompt
}

func (s *Server) runSession(host *sessionHost, ses Session, workDir string, companions []harness.CompanionRoot, mapper *sessionMapper, policy *tieredPolicy, turnID string, history []agent.Message, env turnEnv) {
	defer host.markSettled()
	defer s.finishSession(ses.ThreadID, ses.ID)
	// D56: revoke any turn-scoped secret leases as soon as the turn finishes.
	defer s.revokeSessionSecrets(ses.ID, "turn ended")
	// Wave 3.7: expire any turn-scoped worktree trust leases as soon as the
	// turn finishes, fails, or is stopped.
	defer s.expireSessionLeases(ses.ThreadID, ses.ID, "turn_ended")
	// The origin stays readable (finalizeTurn, the terminal events) until the
	// session is fully over, then is forgotten on every exit path.
	defer s.dropSessionOrigin(ses.ID)
	// Wave 2B: the voice-call flag is cleared when the turn settles, and any
	// flag left for the session (steers whose drain never consumed them) goes
	// with it.
	defer s.voiceCalls.take(ses.ID)
	defer s.voiceCalls.dropThread(ses.ID)
	defer sessionHarnessOverride.Delete(ses.ID)

	// The loop inside the turn runs behind the harness seam (H1,
	// HARNESS_PLUGINS_DESIGN §4). Everything around it — finalize, the
	// running slot, the terminal record, queued follow-ups — stays here.
	io := &sessionTurnIO{server: s, host: host, ses: ses, turnID: turnID, mapper: mapper, policy: policy}
	artDir := s.artifactsDir(ses.ThreadID)
	// Ensure the thread's artifacts dir exists before launching a Landlock-
	// confined harness so ExtraRead includes it even on a thread's first turn
	// (before html_preview or preview_snapshot writes the first PNG).
	_ = os.MkdirAll(artDir, 0o700)
	turnPrompt := env.prompt
	if turnPrompt == "" {
		turnPrompt = ses.Task
	}
	spec := harness.TurnSpec{
		ThreadID:       ses.ThreadID,
		SessionID:      ses.ID,
		TurnID:         turnID,
		Workdir:        workDir,
		ArtifactsDir:   artDir,
		CompanionRoots: companions,
		Prompt:         turnPrompt,
		Mode:           ses.Mode,
		Model:          ses.Model,
		Effort:         env.effort,
		Endpoint:       harness.Endpoint{ID: env.endpoint.ID, BaseURL: env.endpoint.BaseURL, Key: env.endpoint.Key},
		Child:          ses.Child,
		History:        history,
		MaxToolRounds:  env.maxToolRounds, // H1-B: squad-role override; 0 = server default
	}
	var res harness.TurnResult
	h, overridden, runErr := s.harnessForSession(ses)
	// Capture lightweight before-turn worktree snapshot for coding turns so
	// TurnReceipt reports accurate file deltas and revision identity without
	// ever slowing or failing a turn when git is unavailable.
	if runErr == nil && workDir != "" && !ses.Child {
		var sharedWorkspace bool
		if th, ok := s.store.GetThread(ses.ThreadID); ok {
			if th.WorkspaceOwnership == "root" || th.WorkspaceStrategy == "root" {
				sharedWorkspace = true
			} else if th.WorktreePath != "" {
				var sharing int
				for _, peer := range s.store.ListThreads(th.ProjectID) {
					if peer.ArchivedAt == nil && peer.WorktreePath == th.WorktreePath {
						sharing++
					}
				}
				if sharing > 1 {
					sharedWorkspace = true
				}
			}
		}
		beforeSnap := captureWorktreeSnapshot(context.Background(), workDir)
		epLabel := receiptEndpointLabel(h.ID(), env.endpoint)
		modelName := ses.Model
		mapper.setReceiptBuilder(func(checks storepkg.TurnReceiptChecks, elapsedMS int64) *storepkg.TurnReceipt {
			afterSnap := captureWorktreeSnapshot(context.Background(), workDir)
			files, totalFiles, totalAdd, totalDel, attribution, incomplete := computeTurnReceiptFiles(
				context.Background(), workDir, beforeSnap, afterSnap, sharedWorkspace,
			)
			if totalFiles == 0 && checks.Status == "none" && (!incomplete || (!beforeSnap.isUsable() && !afterSnap.isUsable())) {
				return nil
			}
			return &storepkg.TurnReceipt{
				Files:          files,
				TotalFiles:     totalFiles,
				TotalAdditions: totalAdd,
				TotalDeletions: totalDel,
				ElapsedMS:      elapsedMS,
				Model:          modelName,
				EndpointLabel:  epLabel,
				WorktreeHead:   afterSnap.revision,
				Attribution:    attribution,
				Incomplete:     incomplete,
				Checks:         checks,
			}
		})
	}
	if runErr == nil {
		var closeMCPBridge func()
		if h.ID() != harness.NativeID {
			// A per-turn override harness never resumes (nor records) the
			// thread's own harness session.
			if th, ok := s.store.GetThread(ses.ThreadID); ok && th.HarnessSessionRef != nil && !overridden {
				spec.ResumeRef = *th.HarnessSessionRef
			}
			mcpServers := s.mcpForHarness()
			if bridgeSrv, cleanup, berr := s.openTurnMCPBridge(host.ctx, io); berr == nil {
				closeMCPBridge = cleanup
				mcpServers = append([]harness.MCPServer{bridgeSrv}, mcpServers...)
			} else {
				s.event("harness.mcp_bridge_failed", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID},
					map[string]any{"harness": h.ID(), "error": berr.Error()})
				runErr = fmt.Errorf("workbench mcp bridge unavailable: %w", berr)
			}
			spec.MCPServers = mcpServers
		}
		if closeMCPBridge != nil {
			defer closeMCPBridge()
		}
		if runErr == nil {
			s.applyTomteSoul(&spec, h.ID() == harness.NativeID)
			res, runErr = h.RunTurn(host.ctx, spec, io)
		}
		rec := res
		if overridden {
			rec.ResumeRef = "" // must not overwrite the thread's harness session ref
		}
		s.recordHarnessTurn(ses.ThreadID, turnID, h.ID(), rec)
	}
	final := res.Final

	// Terminal transition. close settles the stop-vs-finish race: a stop
	// that lost the race is told "already terminal" (409), and the reason
	// here is exact. Lines still queued become the next turn unless the
	// operator stopped this one.
	leftover, stoppedByOperator := host.close()
	// The server's stop, not a provider fault: only a context cancellation
	// while the server is draining counts — a genuine provider error that
	// happens to land during shutdown stays an error.
	stoppedByShutdown := runErr != nil && !stoppedByOperator &&
		errors.Is(runErr, context.Canceled) && (s.sessionsCtx.Err() != nil || s.isShuttingDown())

	// If a plugin harness completed without emitting a native EventDone frame,
	// compute and broadcast its TurnReceipt on the live stream before retiring.
	if !mapper.wasDoneEmitted() {
		if receipt := mapper.finalizeReceipt(); receipt != nil {
			mapper.emit(ses.ID, "turn_receipt", receipt)
		}
	}

	// The session executed a conversation turn: settle the turn row and
	// record the assistant's reply BEFORE the terminal record is visible
	// (Task 9.3) — a reload that sees the session terminal must see the
	// complete transcript. The legacy paths pass turnID "" and skip this.
	if turnID != "" {
		s.persistTurnAside(ses, mapper)
		s.finalizeTurn(turnID, ses, final, runErr, stoppedByOperator, stoppedByShutdown)
	}

	// The running slot releases before the terminal record is visible: a
	// follow-up turn must not 409 on a session that is already done. The
	// deferred call is the panic backstop (idempotent; its guard skips a
	// slot a follow-up session has taken).
	s.finishSession(ses.ThreadID, ses.ID)

	now := nowRFC3339()
	stored, _ := s.store.GetSession(ses.ID)
	stored.Status = "finished"
	if runErr != nil {
		stored.Status = "error"
		msg := runErr.Error()
		if stoppedByOperator {
			msg = "session stopped by operator"
		} else if stoppedByShutdown {
			msg = "stopped by server shutdown: " + msg
		}
		stored.Error = &msg
	}
	stored.FinishedAt = &now
	if final != "" {
		stored.FinalContent = &final
	}
	if err := s.store.UpdateSession(stored); err != nil {
		s.event("session.update_failed", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID},
			map[string]any{"error": err.Error()})
	}
	// No session is running anymore: clear the thread's live summary — but
	// only if it still names THIS session (a follow-up turn may have
	// claimed it while the slot was free; its summary must not be wiped).
	// The full record stays queryable through the session endpoints.
	if err := s.store.ClearThreadSessionIf(ses.ThreadID, ses.ID); err != nil {
		s.event("session.update_failed", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID},
			map[string]any{"error": err.Error()})
	}
	host.markSettled()

	// The slot is free. An operator stop cancels pending queued follow-ups
	// (preserving TestStopDropsQueuedFollowUp). Otherwise, handoff/leftover
	// prompts run first, or the next durable queued_messages item starts the
	// next turn (leaving subsequent queued items editable until their turn).
	if stoppedByOperator {
		// A background wake ([Subagent Wake] / [PR Monitor Wake] enqueued as a
		// FIFO item while a turn was running) must survive the operator's stop:
		// the operator cancelled the turn, not the wake. Only operator-
		// submitted follow-ups are dropped (preserving
		// TestStopDropsQueuedFollowUp), and any surviving background wake
		// drains immediately onto the now-free slot.
		n, err := s.cancelPendingOperatorQueued(ses.ThreadID)
		if err == nil && n > 0 {
			s.emitQueueUpdated(ses.ThreadID, "cancelled", nil)
		}
		if !s.isShuttingDown() && !s.loopActiveOnThread(ses.ThreadID) {
			if next, nextOpID, ok, err := s.popNextQueuedMessageWithOperator(ses.ThreadID); err == nil && ok {
				s.deliverQueuedFollowUp(ses.ThreadID, ses.ID, next, nextOpID)
			}
		}
	} else if s.isShuttingDown() {
		// Server.Close is draining: no follow-up turn may start. Queued items
		// stay durable (pending) for the next process; recovery handles them.
		s.event("turn.followup_skipped_shutdown", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID},
			map[string]any{"leftover": len(leftover)})
	} else {
		if len(leftover) > 0 {
			s.startQueuedFollowUpWithOperator(ses.ThreadID, leftover, host.operatorID)
		} else if s.loopActiveOnThread(ses.ThreadID) {
			// A bounded loop (any kind) owns dispatch for this thread: an
			// automatic queued follow-up would race the loop's own turns.
			// The items stay pending for the loop (queue-drain) or for the
			// next idle session end.
		} else if next, nextOpID, ok, err := s.popNextQueuedMessageWithOperator(ses.ThreadID); err == nil && ok {
			s.deliverQueuedFollowUp(ses.ThreadID, ses.ID, next, nextOpID)
		}
	}

	reason := "finished"
	endedPayload := map[string]any{"status": stored.Status}
	if runErr != nil {
		switch {
		case stoppedByOperator:
			reason = "stopped_by_operator"
		case stoppedByShutdown:
			// Server.Close cancelled the run context: the stop is the server's,
			// not a model/provider fault. Distinct reason so the UI and the
			// automations trigger do not read it as an error.
			reason = "stopped_by_server_shutdown"
			endedPayload["stopped_by"] = "server_shutdown"
		default:
			reason = "error"
		}
	}
	sid := ses.ID
	origin := s.sessionOrigin(ses.ID)
	s.emitThreadEvent(ses.ThreadID, &sid, "session_stopped", payloadSessionStopped{SessionID: sid, Reason: reason})
	if th, ok := s.store.GetThread(ses.ThreadID); ok && th.LaunchedByThreadID != nil && *th.LaunchedByThreadID != "" {
		s.emitThreadEvent(*th.LaunchedByThreadID, nil, "subagent.updated", map[string]any{
			"thread_id":  th.ID,
			"project_id": th.ProjectID,
			"status":     stored.Status,
			"reason":     reason,
		})
	}
	s.event("session.ended", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID},
		origin.stamp(endedPayload))
	// session.stopped is the automations trigger for a session's end (any
	// reason: finished, error, stopped_by_operator).
	s.event("session.stopped", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID},
		origin.stamp(map[string]any{"status": stored.Status, "reason": reason}))
}

// deliverQueuedFollowUp starts the turn for a queue item PopNextQueuedMessage
// just claimed (delivered). If Close flipped sessionsClosing between the pop
// and the launch, the launch is refused; the item is then restored to pending
// so the prompt survives the restart instead of staying delivered and lost.
func (s *Server) deliverQueuedFollowUp(threadID, sessionID string, next storepkg.QueuedMessage, operatorID string) {
	s.emitQueueUpdated(threadID, "delivered", &next)
	// Transfer an automation-produced item's provenance and the atomically
	// popped submitting operator's identity to the session its turn starts.
	origin := s.takeQueueOrigin(next.ID)
	if operatorID == "" {
		operatorID = s.takeQueueOperator(next.ID)
	}
	if err := s.startPoppedFollowUp(threadID, next.Text, origin, operatorID); err != nil {
		// A launch refused for a conflict (git operation in progress, a
		// running slot taken, a missing worktree), shutdown, or any transient
		// launch error never started the turn: the popped item goes back to
		// pending instead of staying delivered and lost. It is not retried in
		// a loop — it waits for the next turn end or the operator.
		var conflict errConflict
		switch {
		case s.isShuttingDown():
			s.requeueAfterRefusal(threadID, sessionID, next, origin, operatorID, "server_shutdown")
		case errors.As(err, &conflict):
			reason := "conflict"
			if strings.Contains(err.Error(), "git operation in progress") {
				reason = "git_busy"
			}
			s.requeueAfterRefusal(threadID, sessionID, next, origin, operatorID, reason)
		default:
			s.requeueAfterRefusal(threadID, sessionID, next, origin, operatorID, "launch_failed")
		}
	}
}

// startPoppedFollowUp is startQueuedFollowUpFrom for one popped queue item,
// returning the launch error (which startQueuedFollowUpFrom only logs) so the
// caller can restore the item when the refusal is the server shutting down.
func (s *Server) startPoppedFollowUp(threadID, text string, origin automationOrigin, operatorID string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	ctx := withAutomationOrigin(context.Background(), origin)
	if strings.TrimSpace(operatorID) != "" {
		ctx = withOperatorID(ctx, operatorID)
	}
	_, err := s.startTurn(ctx, threadID, text, "", "", nil)
	if err != nil {
		s.event("turn.followup_failed", eventRefs{threadID: threadID}, map[string]any{"error": err.Error()})
	}
	return err
}

// requeueAfterRefusal flips a popped (delivered) queue item back to pending
// after a shutdown or a conflict refused its follow-up turn. Loud: the
// restore, or its failure, is event-logged (turn.followup_requeued carries
// the reason; shutdown also keeps its legacy turn.followup_requeued_shutdown).
func (s *Server) requeueAfterRefusal(threadID, sessionID string, next storepkg.QueuedMessage, origin automationOrigin, operatorID, reason string) {
	restored, ok, err := s.restoreQueuedMessageWithOperator(threadID, next.ID, origin, operatorID)
	switch {
	case err != nil:
		s.event("turn.followup_requeue_failed", eventRefs{threadID: threadID, sessionID: sessionID},
			map[string]any{"queued_id": next.ID, "error": err.Error()})
	case !ok:
		s.event("turn.followup_requeue_failed", eventRefs{threadID: threadID, sessionID: sessionID},
			map[string]any{"queued_id": next.ID, "error": "item no longer delivered (cancelled or already restored)"})
	default:
		// (An automation origin consumed by takeQueueOrigin is in-memory only
		// and dies with this process; the restart sees a plain pending item.)
		if reason == "server_shutdown" {
			s.event("turn.followup_requeued_shutdown", eventRefs{threadID: threadID, sessionID: sessionID},
				map[string]any{"queued_id": restored.ID})
		}
		s.event("turn.followup_requeued", eventRefs{threadID: threadID, sessionID: sessionID},
			map[string]any{"queued_id": restored.ID, "reason": reason})
		s.emitQueueUpdated(threadID, "requeued", &restored)
	}
}

// loopActiveOnThread reports whether any bounded loop (of any kind) is active
// on the thread.
func (s *Server) loopActiveOnThread(threadID string) bool {
	if s.loopsEngine == nil {
		return false
	}
	_, ok := s.loopsEngine.ActiveForThread(threadID)
	return ok
}

// finalizeTurn settles the turn row the session just executed and records the
// assistant's reply as the turn's message. The turn's state mirrors the
// session's terminal outcome: stopped (operator stop), error, or finished.
// The assistant message is written only when the loop produced content — an
// errored/stopped turn with no reply leaves the transcript with the user's
// message and the turn's terminal state (the reload renders that).
func (s *Server) finalizeTurn(turnID string, ses Session, final string, runErr error, stoppedByOperator, stoppedByShutdown bool) {
	turn, ok := s.store.GetTurn(turnID)
	if !ok {
		s.event("turn.missing", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID}, map[string]any{"turn": turnID})
		return
	}
	now := nowRFC3339()
	turn.FinishedAt = &now
	switch {
	case runErr != nil && (stoppedByOperator || stoppedByShutdown):
		turn.State = "stopped"
	case runErr != nil:
		turn.State = "error"
	default:
		turn.State = "finished"
	}
	// A stopped turn records WHY it stopped: the server's shutdown drain or
	// the operator's stop button — otherwise the persisted turn carries no
	// evidence of the stop and Tomtes look like they ignored messages.
	// Harness-recorded reasons (recordHarnessTurn) always win.
	if turn.State == "stopped" && (turn.StopReason == nil || *turn.StopReason == "") {
		switch {
		case stoppedByShutdown:
			r := "server_restart"
			turn.StopReason = &r
		case stoppedByOperator:
			r := "stopped_by_operator"
			turn.StopReason = &r
		}
	}
	if err := s.store.UpdateTurn(turn); err != nil {
		s.event("turn.update_failed", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID},
			map[string]any{"error": err.Error()})
		return
	}
	if final != "" {
		if _, err := s.store.CreateMessage(storepkg.Message{
			ThreadID: ses.ThreadID,
			TurnID:   turnID,
			Role:     "assistant",
			Text:     final,
		}); err != nil {
			s.event("message.create_failed", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID},
				map[string]any{"error": err.Error()})
		}
	}
	s.event("turn.ended", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID},
		s.sessionOrigin(ses.ID).stamp(map[string]any{"turn": turnID, "state": turn.State, "stopped_by_server_shutdown": stoppedByShutdown}))
	// H1-B: a child thread's turn end (finished / stopped / error / max_rounds)
	// reactively wakes its parent. No-op for non-child threads (fast path);
	// the goroutine keeps the child's terminal path from blocking on a parent
	// turn start. Shutdown guard: exactly the condition that logged
	// turn.followup_skipped_shutdown above — a wake on a thread stopped by
	// the server shutdown would race store.Close() into the closed-DB panic.
	if !stoppedByShutdown && !s.isShuttingDown() {
		if th, ok := s.store.GetThread(ses.ThreadID); ok && isSubagentThread(th) {
			s.spawnWakeEvaluation(th)
		}
	}
}

// durableToolEvent appends one tool frame to the durable event log (Task
// 9.3: tool activity is not a message row; a reload rebuilds the turn's
// tool lines from the durable log, bounded to the turn's session). The
// payload is the same shape the WS frame carries.
func (s *Server) durableToolEvent(threadID, sessionID, kind string, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		s.logf("event marshal failed (kind %s): %v", kind, err)
		return
	}
	s.eventRaw(kind, eventRefs{threadID: threadID, sessionID: sessionID}, raw)
}

// toolDefsFor mirrors the engine's buildToolDefs required-shape (Phase 5:
// pkg/agent/tools.go keeps it unexported and the freeze holds, so the
// product derives defs from its own registry): every param required, all
// typed string with the tool's description — UNLESS the tool declares typed
// parameter schemas via toolpkg.ParameterSchemaProvider, in which case a
// parameter's declared JSON Schema type (string/integer/boolean/object/array,
// with items/properties/required) replaces the string default. Local models
// obey the schema literally: an untyped "edits" ({"type":"string"}) gets
// serialized as a JSON STRING, which parseEditBatch then rejected — the #1
// cause of local-model edit failures. Deterministically sorted for KV-cache
// prefix stability (H1-B): the registry's List() is already sorted, but the
// defs are re-sorted by Name here so a future unsorted registry can never leak
// non-deterministic Go map order into the prompt prefix that Strata/llama.cpp
// caches across turns.
func toolDefsFor(reg interface {
	List() []string
	Get(string) (toolpkg.Tool, bool)
}) []agent.ToolDef {
	defs := []agent.ToolDef{}
	for _, name := range reg.List() {
		t, ok := reg.Get(name)
		if !ok {
			continue
		}
		params := t.Parameters()
		var schemas map[string]toolpkg.PropertySchema
		if p, ok := t.(toolpkg.ParameterSchemaProvider); ok {
			schemas = p.ParameterSchemas()
		}
		required := make([]string, 0, len(params))
		for k := range params {
			required = append(required, k)
		}
		sort.Strings(required)
		props := make(map[string]agent.ToolProperty, len(required))
		for _, k := range required {
			props[k] = agentPropertyFromSchema(params[k], schemas[k])
		}
		if opt, ok := t.(interface{ OptionalParameters() map[string]string }); ok {
			for k, desc := range opt.OptionalParameters() {
				if _, exists := props[k]; !exists {
					props[k] = agentPropertyFromSchema(desc, schemas[k])
				}
			}
		}
		defs = append(defs, agent.ToolDef{Type: "function", Function: agent.ToolFunctionDef{
			Name: t.Name(), Description: t.Description(),
			Parameters: agent.ToolParameters{Type: "object", Properties: props, Required: required},
		}})
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].Function.Name < defs[j].Function.Name })
	return defs
}

// agentPropertyFromSchema builds one native tool property: the tool's typed
// schema when it declares one (falling back to the tool's description when
// the schema leaves it empty), else {type: "string", description: desc}.
func agentPropertyFromSchema(desc string, s toolpkg.PropertySchema) agent.ToolProperty {
	if s.Type == "" {
		return agent.ToolProperty{Type: "string", Description: desc}
	}
	d := desc
	if s.Description != "" {
		d = s.Description
	}
	p := agent.ToolProperty{Type: s.Type, Description: d}
	if s.Items != nil {
		item := agentPropertyFromSchema("", *s.Items)
		p.Items = &item
	}
	if s.Properties != nil {
		p.Properties = make(map[string]agent.ToolProperty, len(s.Properties))
		for k, v := range s.Properties {
			p.Properties[k] = agentPropertyFromSchema("", v)
		}
	}
	if len(s.Required) > 0 {
		p.Required = append([]string(nil), s.Required...)
	}
	return p
}

// finishSession releases the running-slot guard (deferred by runSession).
func (s *Server) finishSession(threadID, sessionID string) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	if s.runningByThread[threadID] == sessionID {
		delete(s.runningByThread, threadID)
	}
	delete(s.hosts, sessionID)
}

// stopSession implements POST /api/v1/sessions/{id}/stop → 200
// {status: "stopping"}. The terminal done event carries the outcome
// (contract). Stopping an already-terminal session is a 409.
func (s *Server) stopSession(ctx context.Context, sessionID string) (Session, error) {
	ses, ok := s.store.GetSession(sessionID)
	if !ok {
		return Session{}, errNotFound("session " + sessionID)
	}
	if isTerminalSessionStatus(ses.Status) {
		// Heal any stale threads.live_session pointer left behind by a race
		// or crash so subsequent thread reads never report this session as
		// running.
		_ = s.store.ClearThreadSessionIf(ses.ThreadID, ses.ID)
		return Session{}, errConflict("session " + sessionID + " is already terminal (status " + ses.Status + ")")
	}
	host, live := s.host(ses.ThreadID, sessionID)
	if !live {
		return Session{}, errConflict("session " + sessionID + " is not running")
	}
	if !host.stop() {
		return Session{}, errConflict("session " + sessionID + " already reached its terminal transition")
	}

	stored, _ := s.store.GetSession(sessionID)
	stored.Status = "stopping"
	if err := s.store.UpdateSession(stored); err != nil {
		return Session{}, err
	}
	s.event("session.stopping", eventRefs{threadID: ses.ThreadID, sessionID: sessionID}, nil)
	return stored, nil
}

// --- running-slot bookkeeping ------------------------------------------------

func (s *Server) runningSession(threadID string) (string, bool) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	id, live := s.runningByThread[threadID]
	return id, live
}

// acquireGitBusy marks threadID as having a git write in flight and returns an
// idempotent release. It refuses (409) when another git op already holds the
// thread, or when a turn is running or being launched on it: the mark and the
// running check are atomic under hostMu, and launchSession refuses while the
// mark is held, so a session and a git write never interleave in one worktree.
func (s *Server) acquireGitBusy(threadID, op string) (func(), error) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	if existing := s.gitBusy[threadID]; existing != "" {
		return nil, errConflict("thread " + threadID + " already has a git operation in progress (" + existing + ")")
	}
	if runningID, live := s.runningByThread[threadID]; live {
		return nil, errConflict("thread " + threadID + " has a running turn (session " + runningID + "): stop it before running a git operation")
	}
	if s.launching[threadID] > 0 {
		return nil, errConflict("thread " + threadID + " is starting a turn: retry the git operation in a moment")
	}
	s.gitBusy[threadID] = op
	released := false
	return func() {
		s.hostMu.Lock()
		defer s.hostMu.Unlock()
		if released {
			return
		}
		released = true
		delete(s.gitBusy, threadID)
	}, nil
}

// gitBusyOp names the git operation in flight on the thread, or "".
func (s *Server) gitBusyOp(threadID string) string {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	return s.gitBusy[threadID]
}

func (s *Server) host(threadID, sessionID string) (*sessionHost, bool) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	h, ok := s.hosts[sessionID]
	if !ok || s.runningByThread[threadID] != sessionID {
		return nil, false
	}
	return h, true
}

func (s *Server) addHost(threadID, sessionID string, host *sessionHost) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	s.hosts[sessionID] = host
	s.runningByThread[threadID] = sessionID
}

// --- session HTTP handlers ----------------------------------------------------

func (s *Server) handleStartSession(w http.ResponseWriter, r *http.Request) {
	var req startSessionRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	ses, err := s.startSession(withOperatorID(r.Context(), s.requestOperatorID(r)), r.PathValue("thread_id"), req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ses)
}

func (s *Server) handleStopSession(w http.ResponseWriter, r *http.Request) {
	ses, err := s.stopSession(r.Context(), r.PathValue("id"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": ses.ID, "status": ses.Status})
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	ses, ok := s.store.GetSession(r.PathValue("id"))
	if !ok {
		mapAPIError(w, errNotFound("session "+r.PathValue("id")))
		return
	}
	writeJSON(w, http.StatusOK, ses)
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.ListSessions(r.PathValue("thread_id")))
}
