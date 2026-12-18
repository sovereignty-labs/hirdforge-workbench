// Phase 3 Bounded Loops: HTTP API + live server hooks for pkg/loops.
//
//   - GET  /api/v1/threads/{id}/loops
//   - POST /api/v1/threads/{id}/loops
//   - GET  /api/v1/loops/{loopId}
//   - POST /api/v1/loops/{loopId}/cancel
//
// Doctrine: sequencing, budgets and the circuit breaker live in pkg/loops; this
// file only supplies the injected effects (shell check, agent turn, review,
// queue claim) and persists/announces what the engine reports. Nothing here
// degrades silently: every terminal outcome is a durable event.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/loops"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

const (
	loopCheckTimeout   = 2 * time.Minute
	loopCheckMaxOutput = 64 * 1024
	loopTurnPoll       = 50 * time.Millisecond
	loopStopGrace      = 5 * time.Second
)

// loopWaitIdleBound caps how long loopWaitIdle may block on an unresponsive
// session even with a live context: an operator Cancel's SIGKILL fallback, so a
// stuck session can never pin a loop goroutine (or its wall-clock budget)
// forever. A var so tests can shrink it.
var loopWaitIdleBound = 10 * time.Minute

// loopQueuePeeks remembers, per thread, the queued message NextQueueItem last
// peeked, so RunTurn can mark it delivered only when it actually runs. The
// engine probes once past MaxIterations; a probe never consumes an item.
type loopQueuePeeks struct {
	mu    sync.Mutex
	items map[string]storepkg.QueuedMessage
}

func (p *loopQueuePeeks) set(threadID string, qm storepkg.QueuedMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.items == nil {
		p.items = map[string]storepkg.QueuedMessage{}
	}
	p.items[threadID] = qm
}

func (p *loopQueuePeeks) take(threadID string) (storepkg.QueuedMessage, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	qm, ok := p.items[threadID]
	delete(p.items, threadID)
	return qm, ok
}

func (p *loopQueuePeeks) clear(threadID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.items, threadID)
}

// initLoopsEngine builds the live loop engine over the server's real hooks.
func (s *Server) initLoopsEngine() {
	s.loopsEngine = loops.NewEngine(s.loopHooks())
}

// loopHooks returns the live hook set (exposed separately so tests can
// override individual hooks while keeping the rest real).
func (s *Server) loopHooks() loops.Hooks {
	peeks := &loopQueuePeeks{}
	return loops.Hooks{
		RunCheck: s.loopRunCheck,
		RunTurn: func(ctx context.Context, threadID, prompt string) (loops.TurnResult, error) {
			return s.loopRunTurn(ctx, threadID, prompt, peeks)
		},
		RunReview: func(ctx context.Context, threadID, goal, reviewPrompt string) (loops.ReviewResult, error) {
			return s.loopRunReview(ctx, threadID, goal, reviewPrompt, peeks)
		},
		RunReviewTurn: func(ctx context.Context, threadID, prompt, reviewHarness, reviewModel string) (loops.TurnResult, error) {
			return s.loopRunReviewTurn(ctx, threadID, prompt, reviewHarness, reviewModel, peeks)
		},
		NextQueueItem: func(ctx context.Context, threadID string) (*loops.QueueItem, error) {
			return s.loopNextQueueItem(threadID, peeks)
		},
		OnIteration: s.loopOnIteration,
		OnEvent:     s.loopOnEvent,
	}
}

// loopWorkDir is the directory a verify command runs in: the thread's
// worktree, else its project path.
func (s *Server) loopWorkDir(threadID string) (string, error) {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return "", fmt.Errorf("thread %s not found", threadID)
	}
	if th.WorktreePath != "" {
		return th.WorktreePath, nil
	}
	if p, ok := s.store.GetProject(th.ProjectID); ok && p.Path != "" {
		return p.Path, nil
	}
	return "", fmt.Errorf("thread %s has no worktree or project path", threadID)
}

// cappedBuffer keeps at most max bytes (the head), noting truncation.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	room := c.max - c.buf.Len()
	if room > 0 {
		if len(p) <= room {
			c.buf.Write(p)
		} else {
			c.buf.Write(p[:room])
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.truncated {
		return c.buf.String() + "\n...[output truncated]"
	}
	return c.buf.String()
}

func (s *Server) loopRunCheck(ctx context.Context, threadID, command string) (loops.CheckResult, error) {
	dir, err := s.loopWorkDir(threadID)
	if err != nil {
		return loops.CheckResult{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, loopCheckTimeout)
	defer cancel()
	out := &cappedBuffer{max: loopCheckMaxOutput}
	cmd := exec.CommandContext(cctx, "sh", "-c", command)
	cmd.Dir = dir
	// A verify command runs agent-written code (the tests the loop is trying
	// to make pass). It gets the same environment host_exec gives a command:
	// the server's own HIRDFORGE_WORKBENCH_* settings — bearer token, forge
	// token, keyring key — are not part of it.
	cmd.Env = buildHostExecEnv(os.Environ(), nil)
	cmd.Stdout = out
	cmd.Stderr = out
	// A killed shell can leave grandchildren holding the pipes; bound the wait.
	cmd.WaitDelay = 2 * time.Second
	start := time.Now()
	runErr := cmd.Run()
	res := loops.CheckResult{Passed: runErr == nil, Output: out.String(), Duration: time.Since(start)}
	if runErr == nil {
		return res, nil
	}
	if ctx.Err() != nil { // loop cancelled / wall clock: the engine classifies it
		return loops.CheckResult{}, ctx.Err()
	}
	var ee *exec.ExitError
	switch {
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		res.ExitCode = -1
		res.Output += fmt.Sprintf("\n[verify command timed out after %s]", loopCheckTimeout)
	case errors.As(runErr, &ee):
		res.ExitCode = ee.ExitCode()
	default:
		return loops.CheckResult{}, fmt.Errorf("run verify command: %w", runErr)
	}
	return res, nil
}

// loopRunTurn starts one agent turn and waits for the thread to go idle.
func (s *Server) loopRunTurn(ctx context.Context, threadID, prompt string, peeks *loopQueuePeeks) (loops.TurnResult, error) {
	if err := s.loopWaitIdle(ctx, threadID, ""); err != nil {
		return loops.TurnResult{}, err
	}
	return s.startLoopTurn(ctx, threadID, prompt, peeks)
}

// startLoopTurn runs the turn itself; the caller has already waited for idle.
func (s *Server) startLoopTurn(ctx context.Context, threadID, prompt string, peeks *loopQueuePeeks) (loops.TurnResult, error) {
	// Provenance: this turn descends from the loop (and, for queue-drain,
	// possibly from an automation-produced queued item) — stamp the session so
	// its turn.ended / session.stopped events cannot re-trigger an automation.
	origin := s.loopOriginForThread(threadID)
	// queue-drain: claim the peeked item now that it is actually being run.
	// The claim is by ID and atomic: an item cancelled (or already delivered)
	// since the peek is an explicit error — never a silent run of a stale item
	// and never a pop of some other item.
	// deliveredQueueID, when set, is a queued message marked delivered whose
	// session launch has not succeeded yet: P1-3 — if the launch fails, the
	// item is restored to pending instead of being silently lost.
	deliveredQueueID := ""
	var queueOrigin automationOrigin
	var queueOperator string
	if peeked, ok := peeks.take(threadID); ok && peeked.Text == prompt {
		claimed, claimedOp, found, err := s.claimQueuedMessageWithOperator(peeked.ID)
		switch {
		case err != nil:
			return loops.TurnResult{}, fmt.Errorf("claim queued message %s: %w", peeked.ID, err)
		case !found:
			// Do NOT delete queue origin or operator identity here: this caller
			// lost the claim race, so the winning/restoring consumer still owns
			// the item's operator identity under queueOpMu.
			s.event("loop.queue_claim_lost", eventRefs{threadID: threadID},
				map[string]any{"queued_message": peeked.ID})
			return loops.TurnResult{}, fmt.Errorf("queued message %s is no longer pending (cancelled or already delivered); not run", peeked.ID)
		}
		if claimed.Text != prompt {
			// Edited between the peek and the claim: the operator's latest
			// text is what runs, announced loudly.
			s.event("loop.queue_claim_edited", eventRefs{threadID: threadID},
				map[string]any{"queued_message": claimed.ID})
			prompt = claimed.Text
		}
		queueOrigin = s.takeQueueOrigin(claimed.ID)
		queueOperator = claimedOp
		origin = origin.higher(queueOrigin)
		s.emitQueueUpdated(threadID, "delivered", &claimed)
		deliveredQueueID = claimed.ID
		if queueOperator != "" {
			ctx = withOperatorID(ctx, queueOperator)
		}
	}
	ses, err := s.startSession(withAutomationOrigin(ctx, origin), threadID, startSessionRequest{Task: prompt})
	if err != nil {
		// P1-3: the launch failed after the queued message was claimed and
		// marked delivered: atomically restore it to pending AND restore its
		// submitting operator identity under s.queueOpMu so no concurrent pop
		// or claim can observe the restored item without its operator identity.
		if deliveredQueueID != "" {
			restoreOp := queueOperator
			if restoreOp == "" {
				restoreOp, _ = operatorIDFromCtx(ctx)
			}
			if restored, ok, rerr := s.restoreQueuedMessageWithOperator(threadID, deliveredQueueID, queueOrigin, restoreOp); rerr == nil && ok {
				s.event("loop.queue_restore_failed_launch", eventRefs{threadID: threadID},
					map[string]any{"queued_message": restored.ID})
				s.emitQueueUpdated(threadID, "restored", &restored)
			} else {
				s.event("loop.queue_restore_failed", eventRefs{threadID: threadID},
					map[string]any{"queued_message": deliveredQueueID, "error": fmt.Sprint(rerr)})
			}
		}
		return loops.TurnResult{}, err
	}
	if err := s.loopWaitIdle(ctx, threadID, ses.ID); err != nil {
		// Cancelled mid-turn: stop the session, give it a bounded grace.
		_, _ = s.stopSession(context.Background(), ses.ID)
		gctx, cancel := context.WithTimeout(context.Background(), loopStopGrace)
		defer cancel()
		_ = s.loopWaitIdle(gctx, threadID, ses.ID)
		return loops.TurnResult{TurnID: ses.ID}, err
	}
	final, ok := s.store.GetSession(ses.ID)
	if !ok {
		return loops.TurnResult{TurnID: ses.ID}, fmt.Errorf("session %s vanished", ses.ID)
	}
	res := loops.TurnResult{TurnID: ses.ID, Summary: s.loopLastAssistantText(final)}
	if final.Status == "error" {
		msg := "session ended in error"
		if final.Error != nil && *final.Error != "" {
			msg = *final.Error
		}
		return res, errors.New(msg)
	}
	return res, nil
}

// loopWaitIdle blocks until session sessionID (or, when empty, any session) is
// no longer the thread's running one, honoring ctx. It is also bounded by
// loopWaitIdleBound on its own: an unresponsive session (one that ignores
// stop) must never pin the caller forever even when ctx stays live.
func (s *Server) loopWaitIdle(ctx context.Context, threadID, sessionID string) error {
	bounded, cancel := context.WithTimeout(ctx, loopWaitIdleBound)
	defer cancel()
	t := time.NewTicker(loopTurnPoll)
	defer t.Stop()
	for {
		id, live := s.runningSession(threadID)
		if !live || (sessionID != "" && id != sessionID) {
			return nil
		}
		select {
		case <-bounded.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Bound elapsed with a live ctx: the session is unresponsive.
			// SIGKILL it so the wait cannot be retried into forever.
			if sessionID != "" {
				_, _ = s.stopSession(context.Background(), sessionID)
			}
			return fmt.Errorf("thread %s still busy after %s (session %q unresponsive)", threadID, loopWaitIdleBound, sessionID)
		case <-t.C:
		}
	}
}

func (s *Server) loopLastAssistantText(ses Session) string {
	if ses.FinalContent != nil && strings.TrimSpace(*ses.FinalContent) != "" {
		return *ses.FinalContent
	}
	for _, t := range s.store.ListTurns(ses.ThreadID) {
		if t.SessionID == nil || *t.SessionID != ses.ID {
			continue
		}
		msgs := s.store.ListMessagesByTurn(t.ID)
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "assistant" && strings.TrimSpace(msgs[i].Text) != "" {
				return msgs[i].Text
			}
		}
	}
	return ""
}

func loopReviewPrompt(goal, custom string) string { return loops.ReviewTurnPrompt(goal, custom) }

func (s *Server) loopRunReview(ctx context.Context, threadID, goal, reviewPrompt string, peeks *loopQueuePeeks) (loops.ReviewResult, error) {
	tr, err := s.loopRunTurn(ctx, threadID, loopReviewPrompt(goal, reviewPrompt), peeks)
	if err != nil {
		return loops.ReviewResult{Err: err}, nil
	}
	approved := loops.ReviewApproved(tr.Summary)
	return loops.ReviewResult{Approved: approved, Feedback: tr.Summary}, nil
}

// loopRunReviewTurn runs the cross-model reviewer's turn: the thread's own
// worktree and transcript, but the harness/model named by the loop spec,
// applied per turn only — the thread's saved harness/model are never written.
// An unusable override is a loud error (the loop fails with it), never a
// silent fall back to the primary model.
func (s *Server) loopRunReviewTurn(ctx context.Context, threadID, prompt, reviewHarness, reviewModel string, peeks *loopQueuePeeks) (loops.TurnResult, error) {
	if reviewHarness != "" && reviewHarness != harness.NativeID {
		if _, ok := s.harnesses[reviewHarness]; !ok {
			return loops.TurnResult{}, fmt.Errorf("review harness %q: unknown harness (%s)", reviewHarness, s.knownHarnesses())
		}
	}
	if reviewHarness != "" {
		if th, ok := s.store.GetThread(threadID); ok && !s.pluginModeAllowed(reviewHarness, th.AccessMode) {
			return loops.TurnResult{}, errNeedsSandbox(reviewHarness, th.AccessMode)
		}
	}
	ov := turnOverride{harness: reviewHarness, model: reviewModel}
	// The pending harness binding is keyed on the exact prompt; wait for any
	// in-flight session first so it is not left bound across another turn.
	if err := s.loopWaitIdle(ctx, threadID, ""); err != nil {
		return loops.TurnResult{}, err
	}
	setPendingTurnHarness(threadID, prompt, reviewHarness)
	defer clearPendingTurnHarness(threadID, prompt)
	return s.loopRunTurn(withTurnOverride(ctx, ov), threadID, prompt, peeks)
}

// loopNextQueueItem peeks the first pending queued message. It never consumes
// it: loopRunTurn claims the peeked item only when it runs, so the engine's
// extra probe past MaxIterations cannot lose an unprocessed item.
func (s *Server) loopNextQueueItem(threadID string, peeks *loopQueuePeeks) (*loops.QueueItem, error) {
	for _, qm := range s.store.ListQueuedMessages(threadID, false) {
		if qm.Status != storepkg.QueueStatusPending {
			continue
		}
		peeks.set(threadID, qm)
		return &loops.QueueItem{ID: qm.ID, Content: qm.Text}, nil
	}
	peeks.clear(threadID)
	return nil, nil
}

func (s *Server) loopOnIteration(loopID string, rec loops.IterationRecord) {
	err := s.store.AppendLoopIteration(storepkg.LoopIteration{
		LoopID:     loopID,
		Iteration:  rec.Iteration,
		Phase:      rec.Phase,
		Passed:     rec.Passed,
		Summary:    rec.Summary,
		Error:      rec.Error,
		StartedAt:  rec.StartedAt.UTC().Format(time.RFC3339),
		FinishedAt: rec.FinishedAt.UTC().Format(time.RFC3339),
	})
	if err != nil {
		s.event("loop.persist_failed", eventRefs{}, map[string]any{"loop_id": loopID, "error": err.Error()})
	}
}

func loopTerminal(status string) bool {
	switch status {
	case loops.StatusCompleted, loops.StatusExhausted, loops.StatusFailed, loops.StatusCancelled:
		return true
	}
	return false
}

// loopOriginForThread is the provenance of the thread's active loop (zero
// when none, or when the loop was operator-started).
func (s *Server) loopOriginForThread(threadID string) automationOrigin {
	if s.loopsEngine == nil {
		return automationOrigin{}
	}
	st, ok := s.loopsEngine.ActiveForThread(threadID)
	if !ok {
		return automationOrigin{}
	}
	return s.loopOrigin(st.Spec.ID)
}

func (s *Server) loopOnEvent(ev loops.LoopEvent) {
	var finished *string
	if loopTerminal(ev.Status) {
		f := ev.TS.UTC().Format(time.RFC3339)
		finished = &f
	}
	if err := s.store.UpdateLoopRun(ev.LoopID, ev.Status, ev.Iteration, ev.Message, finished); err != nil {
		s.event("loop.persist_failed", eventRefs{threadID: ev.ThreadID}, map[string]any{"loop_id": ev.LoopID, "error": err.Error()})
	}
	s.emitThreadEvent(ev.ThreadID, nil, ev.Kind, ev)
	// Recursion guard: a loop an automation started stamps every event it
	// emits with that automation's provenance, so loop.completed / loop.failed
	// / loop.exhausted can never re-trigger an automation. The entry is
	// dropped once the terminal event has been emitted.
	body := map[string]any{
		"loop_id":   ev.LoopID,
		"status":    ev.Status,
		"iteration": ev.Iteration,
		"message":   ev.Message,
	}
	if ev.Kind == loops.EventStarted {
		if run, err := s.store.GetLoopRun(ev.LoopID); err == nil {
			if run.ReviewHarness != "" {
				body["review_harness"] = run.ReviewHarness
			}
			if run.ReviewModel != "" {
				body["review_model"] = run.ReviewModel
			}
		}
	}
	payload := s.loopOrigin(ev.LoopID).stamp(body)
	s.event(ev.Kind, eventRefs{threadID: ev.ThreadID}, payload)
	// Key on the event KIND, not its status: the last loop.iteration.completed
	// already carries the loop's terminal status, but the loop's own terminal
	// event (the one automations listen for) follows it.
	if loopTerminalKind(ev.Kind) {
		s.dropLoopOrigin(ev.LoopID)
	}
}

// loopTerminalKind reports whether kind is the engine's final event for a loop.
func loopTerminalKind(kind string) bool {
	switch kind {
	case loops.EventCompleted, loops.EventExhausted, loops.EventFailed, loops.EventCancelled:
		return true
	}
	return false
}

// --- routes -----------------------------------------------------------------

func (s *Server) registerLoopRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/threads/{id}/loops", s.handleListThreadLoops)
	mux.HandleFunc("POST /api/v1/threads/{id}/loops", s.handleStartThreadLoop)
	mux.HandleFunc("GET /api/v1/loops/{loopId}", s.handleGetLoopRun)
	mux.HandleFunc("POST /api/v1/loops/{loopId}/cancel", s.handleCancelLoopRun)
}

type loopRunWithIterations struct {
	storepkg.LoopRun
	Iterations []storepkg.LoopIteration `json:"iterations,omitempty"`
}

func (s *Server) handleListThreadLoops(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	if _, ok := s.store.GetThread(tid); !ok {
		mapAPIError(w, errNotFound("thread "+tid))
		return
	}
	runs, err := s.store.ListLoopRuns(tid, 0)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	activeID := ""
	if s.loopsEngine != nil {
		if st, ok := s.loopsEngine.ActiveForThread(tid); ok {
			activeID = st.Spec.ID
		}
	}
	include := strings.EqualFold(r.URL.Query().Get("include_iterations"), "true") || r.URL.Query().Get("include_iterations") == "1"
	out := make([]loopRunWithIterations, 0, len(runs))
	for _, run := range runs {
		item := loopRunWithIterations{LoopRun: run}
		if include || run.ID == activeID {
			its, err := s.store.ListLoopIterations(run.ID)
			if err != nil {
				mapAPIError(w, err)
				return
			}
			item.Iterations = its
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"loops": out, "active_loop_id": activeID})
}

func (s *Server) handleStartThreadLoop(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	raw, err := readLoopBody(r)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	run, err := s.startLoopFromJSON(tid, raw)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func readLoopBody(r *http.Request) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := jsonDecodeBody(r, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// loopStartRequest is the wire shape of a loop start; also used by event
// automations (StartLoop action) via startLoopFromJSON.
type loopStartRequest struct {
	Kind            string `json:"kind"`
	Goal            string `json:"goal"`
	VerifyCommand   string `json:"verify_command"`
	ReviewPrompt    string `json:"review_prompt"`
	ReviewHarness   string `json:"review_harness"`
	ReviewModel     string `json:"review_model"`
	MaxIterations   int    `json:"max_iterations"`
	MaxWallClockSec int    `json:"max_wall_clock_sec"`
	StopOnError     bool   `json:"stop_on_error"`
}

func newLoopRunID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "loop_" + hex.EncodeToString(b[:])
}

// startLoopFromJSON parses a loop-start request over loops.NewSpec (so
// stop_on_error defaults to true), validates it, persists the run row, and
// launches the engine on the server's background context. Errors are typed
// for mapAPIError: 400 invalid spec, 404 thread, 409 busy/archived.
func (s *Server) startLoopFromJSON(threadID string, raw json.RawMessage) (storepkg.LoopRun, error) {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return storepkg.LoopRun{}, errNotFound("thread " + threadID)
	}
	if th.ArchivedAt != nil {
		return storepkg.LoopRun{}, errConflict("thread " + threadID + " is archived: no loops")
	}
	if s.loopsEngine == nil {
		return storepkg.LoopRun{}, errUnavailable("loop engine is not initialised")
	}
	spec := loops.NewSpec(threadID, "")
	req := loopStartRequest{StopOnError: spec.StopOnError}
	if len(raw) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			return storepkg.LoopRun{}, errInvalid("invalid loop request: " + err.Error())
		}
	}
	if req.MaxWallClockSec < 0 {
		return storepkg.LoopRun{}, errInvalid("max_wall_clock_sec must not be negative")
	}
	spec.Kind = strings.TrimSpace(req.Kind)
	spec.Goal = req.Goal
	spec.VerifyCommand = req.VerifyCommand
	spec.ReviewPrompt = req.ReviewPrompt
	spec.ReviewHarness = req.ReviewHarness
	spec.ReviewModel = req.ReviewModel
	spec.MaxIterations = req.MaxIterations
	spec.MaxWallClock = time.Duration(req.MaxWallClockSec) * time.Second
	spec.StopOnError = req.StopOnError
	if err := loops.ValidateSpec(&spec); err != nil {
		return storepkg.LoopRun{}, errInvalid(strings.TrimPrefix(err.Error(), loops.ErrInvalidSpec.Error()+": "))
	}
	if err := s.validateLoopReviewer(th, spec); err != nil {
		return storepkg.LoopRun{}, err
	}
	if st, active := s.loopsEngine.ActiveForThread(threadID); active {
		return storepkg.LoopRun{}, errConflict(fmt.Sprintf("thread %s already has an active loop %s", threadID, st.Spec.ID))
	}

	spec.ID = newLoopRunID()
	started := nowRFC3339()
	row, err := s.store.CreateLoopRun(storepkg.LoopRun{
		ID:              spec.ID,
		ThreadID:        threadID,
		Kind:            spec.Kind,
		Status:          loops.StatusRunning,
		Goal:            spec.Goal,
		VerifyCommand:   spec.VerifyCommand,
		ReviewHarness:   spec.ReviewHarness,
		ReviewModel:     spec.ReviewModel,
		MaxIterations:   spec.MaxIterations,
		MaxWallClockSec: int(spec.MaxWallClock / time.Second),
		StartedAt:       &started,
	})
	if err != nil {
		return storepkg.LoopRun{}, err
	}
	if _, err := s.loopsEngine.Start(s.bgContext(), spec); err != nil {
		// The row exists but the engine refused (lost a race, missing hook):
		// record it loudly rather than leave a phantom "running" row.
		fin := nowRFC3339()
		_ = s.store.UpdateLoopRun(spec.ID, loops.StatusFailed, 0, "start rejected: "+err.Error(), &fin)
		s.event("loop.failed", eventRefs{threadID: threadID},
			map[string]any{"loop_id": spec.ID, "status": loops.StatusFailed, "message": "start rejected: " + err.Error()})
		switch {
		case errors.Is(err, loops.ErrAlreadyActive):
			return storepkg.LoopRun{}, errConflict(err.Error())
		case errors.Is(err, loops.ErrInvalidSpec):
			return storepkg.LoopRun{}, errInvalid(err.Error())
		default:
			return storepkg.LoopRun{}, errInternal(err.Error())
		}
	}
	// Re-read: the engine goroutine may already have advanced the row.
	if cur, err := s.store.GetLoopRun(spec.ID); err == nil {
		row = cur
	}
	return row, nil
}

// validateLoopReviewer rejects, at start, a cross-model reviewer that could
// never run: an uninstalled harness or a model the (override) harness does
// not offer. Both are loud 400s here instead of a mid-loop failure.
func (s *Server) validateLoopReviewer(th storepkg.Thread, spec loops.Spec) error {
	if spec.ReviewHarness == "" && spec.ReviewModel == "" {
		return nil
	}
	if spec.ReviewHarness != "" && spec.ReviewHarness != harness.NativeID {
		if _, ok := s.harnesses[spec.ReviewHarness]; !ok {
			return errInvalid("unknown review_harness " + spec.ReviewHarness + ": " + s.knownHarnesses())
		}
	}
	if spec.ReviewHarness != "" && !s.pluginModeAllowed(spec.ReviewHarness, th.AccessMode) {
		return errNeedsSandbox(spec.ReviewHarness, th.AccessMode)
	}
	if spec.ReviewModel == "" {
		return nil
	}
	rth := th
	if spec.ReviewHarness != "" {
		rth.HarnessID = spec.ReviewHarness
	}
	ep, err := s.resolveEndpointForThread(rth)
	if err != nil {
		return err
	}
	return s.acceptModel(s.bgContext(), spec.ReviewModel, rth, &ep)
}

func (s *Server) handleGetLoopRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("loopId")
	run, err := s.store.GetLoopRun(id)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	its, err := s.store.ListLoopIterations(id)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"loop": run, "iterations": its})
}

func (s *Server) cancelLoopRun(ctx context.Context, id string) (storepkg.LoopRun, error) {
	run, err := s.store.GetLoopRun(id)
	if err != nil {
		return storepkg.LoopRun{}, err
	}
	if loopTerminal(run.Status) {
		return storepkg.LoopRun{}, errConflict("loop " + id + " already finished (" + run.Status + ")")
	}
	if s.loopsEngine == nil {
		return storepkg.LoopRun{}, errUnavailable("loop engine is not initialised")
	}
	if err := s.loopsEngine.Cancel(id); err != nil {
		switch {
		case errors.Is(err, loops.ErrNotActive):
			return storepkg.LoopRun{}, errConflict(err.Error())
		case errors.Is(err, loops.ErrNotFound):
			// Persisted but not known to this process (e.g. orphaned by a
			// restart): loud 409, never a silent success.
			return storepkg.LoopRun{}, errConflict("loop " + id + " is not active in this server process")
		default:
			return storepkg.LoopRun{}, errInternal(err.Error())
		}
	}
	// Cancellation is cooperative; wait briefly so the response usually
	// reflects the terminal row.
	wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, _ = s.loopsEngine.Wait(wctx, id)
	return s.store.GetLoopRun(id)
}

func (s *Server) handleCancelLoopRun(w http.ResponseWriter, r *http.Request) {
	cur, err := s.cancelLoopRun(r.Context(), r.PathValue("loopId"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"loop": cur})
}
