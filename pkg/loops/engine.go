// Package loops is the harness-level bounded loop engine (Phase 3).
//
// Doctrine: determinism over agency at the harness level. Sequencing, retries,
// iteration budgets, wall-clock budgets, and the circuit breaker live here, in
// code; the model only ever runs *inside* a RunTurn/RunReview hook. Every hook
// is injected (Hooks) so the server wiring is trivial and tests are fully
// deterministic. Nothing degrades silently: every stop reason is recorded on
// the RunState and emitted as a LoopEvent.
package loops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Loop kinds.
const (
	KindVerifyUntilGreen   = "verify-until-green"
	KindImplementReviewFix = "implement-review-fix"
	KindQueueDrain         = "queue-drain"
)

// Loop statuses.
const (
	StatusPending   = "pending"
	StatusRunning   = "running"
	StatusCompleted = "completed"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
	StatusExhausted = "exhausted"
)

// Event kinds.
const (
	EventStarted            = "loop.started"
	EventIterationStarted   = "loop.iteration.started"
	EventIterationCompleted = "loop.iteration.completed"
	EventCompleted          = "loop.completed"
	EventExhausted          = "loop.exhausted"
	EventFailed             = "loop.failed"
	EventCancelled          = "loop.cancelled"
)

// Defaults and hard caps.
const (
	DefaultVerifyIterations = 3
	MaxVerifyIterations     = 10
	DefaultReviewIterations = 2
	MaxReviewIterations     = 6
	DefaultQueueIterations  = 10
	MaxQueueIterations      = 20

	DefaultMaxWallClock = 15 * time.Minute
	HardMaxWallClock    = 60 * time.Minute

	DefaultMaxConsecutiveFailures = 2

	// MaxRepairOutputChars bounds the failing-output tail embedded in a repair prompt.
	MaxRepairOutputChars = 4000
	// signatureChars is how much of the failing output feeds the failure signature.
	signatureChars = 200
)

// Errors returned by the engine. They are comparable with errors.Is.
var (
	ErrInvalidSpec   = errors.New("loops: invalid spec")
	ErrAlreadyActive = errors.New("loops: thread already has an active loop")
	ErrNotFound      = errors.New("loops: loop not found")
	ErrNotActive     = errors.New("loops: loop is not active")
	ErrMissingHook   = errors.New("loops: required hook not configured")
	ErrShutdown      = errors.New("loops: engine is shut down")
)

// Spec describes one bounded loop run.
type Spec struct {
	ID                     string        `json:"id"`
	ThreadID               string        `json:"thread_id"`
	Kind                   string        `json:"kind"`
	Goal                   string        `json:"goal,omitempty"`
	VerifyCommand          string        `json:"verify_command,omitempty"` // required for verify-until-green
	ReviewPrompt           string        `json:"review_prompt,omitempty"`  // optional custom review prompt for implement-review-fix
	ReviewHarness          string        `json:"review_harness,omitempty"` // optional cross-model reviewer harness (implement-review-fix only)
	ReviewModel            string        `json:"review_model,omitempty"`   // optional cross-model reviewer model (implement-review-fix only)
	MaxIterations          int           `json:"max_iterations"`
	MaxWallClock           time.Duration `json:"max_wall_clock"`           // default 15m, hard cap 60m
	MaxConsecutiveFailures int           `json:"max_consecutive_failures"` // default 2 (circuit breaker on identical consecutive failure signatures)
	StopOnError            bool          `json:"stop_on_error"`            // used by queue-drain (default true; see NewSpec)
}

// NewSpec returns a Spec for kind/thread with StopOnError defaulted to true.
// A bool's zero value cannot express "default true", so API layers should
// decode request bodies over NewSpec(...) (json.Unmarshal only overwrites the
// fields present) rather than over a zero Spec.
func NewSpec(threadID, kind string) Spec {
	return Spec{ThreadID: threadID, Kind: kind, StopOnError: true}
}

// ValidateSpec applies safe defaults to s in place, enforces the hard caps, and
// validates the fields each kind requires. Out-of-range values are rejected
// (loudly) rather than clamped. Zero values select the default.
func ValidateSpec(s *Spec) error {
	if s == nil {
		return fmt.Errorf("%w: nil spec", ErrInvalidSpec)
	}
	if strings.TrimSpace(s.ThreadID) == "" {
		return fmt.Errorf("%w: thread_id is required", ErrInvalidSpec)
	}
	s.ReviewHarness = strings.TrimSpace(s.ReviewHarness)
	s.ReviewModel = strings.TrimSpace(s.ReviewModel)
	if s.ReviewHarness != "" || s.ReviewModel != "" {
		if s.Kind != KindImplementReviewFix {
			return fmt.Errorf("%w: review_harness/review_model only apply to %s loops", ErrInvalidSpec, KindImplementReviewFix)
		}
		for name, v := range map[string]string{"review_harness": s.ReviewHarness, "review_model": s.ReviewModel} {
			if err := validateReviewerField(name, v); err != nil {
				return err
			}
		}
	}
	var def, hard int
	switch s.Kind {
	case KindVerifyUntilGreen:
		def, hard = DefaultVerifyIterations, MaxVerifyIterations
		if strings.TrimSpace(s.VerifyCommand) == "" {
			return fmt.Errorf("%w: verify_command is required for %s", ErrInvalidSpec, s.Kind)
		}
	case KindImplementReviewFix:
		def, hard = DefaultReviewIterations, MaxReviewIterations
	case KindQueueDrain:
		def, hard = DefaultQueueIterations, MaxQueueIterations
	default:
		return fmt.Errorf("%w: unknown kind %q", ErrInvalidSpec, s.Kind)
	}
	switch {
	case s.MaxIterations < 0:
		return fmt.Errorf("%w: max_iterations must not be negative", ErrInvalidSpec)
	case s.MaxIterations == 0:
		s.MaxIterations = def
	case s.MaxIterations > hard:
		return fmt.Errorf("%w: max_iterations %d exceeds hard cap %d for %s", ErrInvalidSpec, s.MaxIterations, hard, s.Kind)
	}
	switch {
	case s.MaxWallClock < 0:
		return fmt.Errorf("%w: max_wall_clock must not be negative", ErrInvalidSpec)
	case s.MaxWallClock == 0:
		s.MaxWallClock = DefaultMaxWallClock
	case s.MaxWallClock > HardMaxWallClock:
		return fmt.Errorf("%w: max_wall_clock %s exceeds hard cap %s", ErrInvalidSpec, s.MaxWallClock, HardMaxWallClock)
	}
	switch {
	case s.MaxConsecutiveFailures < 0:
		return fmt.Errorf("%w: max_consecutive_failures must be >= 1", ErrInvalidSpec)
	case s.MaxConsecutiveFailures == 0:
		s.MaxConsecutiveFailures = DefaultMaxConsecutiveFailures
	}
	return nil
}

// maxReviewerFieldRunes bounds review_harness / review_model.
const maxReviewerFieldRunes = 128

func validateReviewerField(name, v string) error {
	if utf8.RuneCountInString(v) > maxReviewerFieldRunes {
		return fmt.Errorf("%w: %s exceeds %d characters", ErrInvalidSpec, name, maxReviewerFieldRunes)
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: %s contains a control character", ErrInvalidSpec, name)
		}
	}
	return nil
}

// CheckResult is the outcome of one verification command run.
type CheckResult struct {
	Passed   bool
	ExitCode int
	Output   string
	Duration time.Duration
}

// TurnResult is the outcome of one agent turn.
type TurnResult struct {
	TurnID  string
	Summary string
	Err     error
}

// ReviewResult is the outcome of one review pass.
type ReviewResult struct {
	Approved bool
	Feedback string
	Err      error
}

// QueueItem is one queued operator message.
type QueueItem struct {
	ID      string
	Content string
}

// IterationRecord is one recorded phase of an iteration.
type IterationRecord struct {
	Iteration  int       `json:"iteration"`
	Phase      string    `json:"phase"` // verify | repair | review | fix | final-review | queue
	Passed     bool      `json:"passed"`
	Summary    string    `json:"summary,omitempty"`
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
}

// LoopEvent is emitted through Hooks.OnEvent.
type LoopEvent struct {
	Kind      string    `json:"kind"`
	LoopID    string    `json:"loop_id"`
	ThreadID  string    `json:"thread_id"`
	Iteration int       `json:"iteration,omitempty"`
	Status    string    `json:"status"`
	Message   string    `json:"message,omitempty"`
	TS        time.Time `json:"ts"`
}

// Hooks are the injected effects. Callbacks must be safe to call from the
// loop's goroutine; OnIteration/OnEvent are called synchronously and in order,
// never concurrently for one loop, and must not block for long.
//
// NextQueueItem is a claim: it returns the next item (nil when the queue is
// empty). queue-drain calls it once more after MaxIterations items to learn
// whether items remain; an item claimed by that probe is named in the
// exhaustion reason so it is never lost silently.
type Hooks struct {
	RunCheck  func(ctx context.Context, threadID, command string) (CheckResult, error)
	RunTurn   func(ctx context.Context, threadID, prompt string) (TurnResult, error)
	RunReview func(ctx context.Context, threadID, goal, reviewPrompt string) (ReviewResult, error)
	// RunReviewTurn is optional. When set and the spec names a review_harness
	// and/or review_model, the review step of implement-review-fix runs the
	// reviewer's turn through it (a per-turn harness/model override that must
	// not mutate the thread) instead of RunReview. Implement and fix turns
	// always use RunTurn. The returned TurnResult.Summary is judged by
	// ReviewApproved.
	RunReviewTurn func(ctx context.Context, threadID, prompt, reviewHarness, reviewModel string) (TurnResult, error)
	NextQueueItem func(ctx context.Context, threadID string) (*QueueItem, error)
	OnIteration   func(loopID string, rec IterationRecord)
	OnEvent       func(ev LoopEvent)
}

// RunState is a snapshot of a loop run.
type RunState struct {
	Spec             Spec              `json:"spec"`
	Status           string            `json:"status"`
	CurrentIteration int               `json:"current_iteration"`
	Reason           string            `json:"reason,omitempty"`
	StartedAt        time.Time         `json:"started_at"`
	FinishedAt       *time.Time        `json:"finished_at,omitempty"`
	Iterations       []IterationRecord `json:"iterations"`
}

func (s RunState) terminal() bool {
	switch s.Status {
	case StatusCompleted, StatusFailed, StatusCancelled, StatusExhausted:
		return true
	}
	return false
}

type run struct {
	state     RunState
	cancel    context.CancelFunc
	cancelled bool // set by Cancel; distinguishes operator cancel from timeout
	done      chan struct{}
}

// Engine runs bounded loops. It is safe for concurrent use.
type Engine struct {
	hooks Hooks

	mu       sync.Mutex
	runs     map[string]*run
	byThread map[string]string // threadID -> active loopID
	shutdown bool              // set by Shutdown: no new loops start
}

// NewEngine builds an engine over hooks.
func NewEngine(hooks Hooks) *Engine {
	return &Engine{hooks: hooks, runs: map[string]*run{}, byThread: map[string]string{}}
}

func (e *Engine) requireHooks(kind string) error {
	missing := func(name string) error { return fmt.Errorf("%w: %s (needed by %s)", ErrMissingHook, name, kind) }
	switch kind {
	case KindVerifyUntilGreen:
		if e.hooks.RunCheck == nil {
			return missing("RunCheck")
		}
		if e.hooks.RunTurn == nil {
			return missing("RunTurn")
		}
	case KindImplementReviewFix:
		if e.hooks.RunReview == nil {
			return missing("RunReview")
		}
		if e.hooks.RunTurn == nil {
			return missing("RunTurn")
		}
	case KindQueueDrain:
		if e.hooks.NextQueueItem == nil {
			return missing("NextQueueItem")
		}
		if e.hooks.RunTurn == nil {
			return missing("RunTurn")
		}
	}
	return nil
}

func newLoopID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "loop_" + hex.EncodeToString(b[:])
}

// Start validates spec, rejects it if the thread already has an active loop,
// and launches the loop in its own goroutine. The loop's context derives from
// ctx (cancelling ctx cancels the loop) and is bounded by spec.MaxWallClock.
// It returns the loop id.
func (e *Engine) Start(ctx context.Context, spec Spec) (string, error) {
	if err := ValidateSpec(&spec); err != nil {
		return "", err
	}
	if err := e.requireHooks(spec.Kind); err != nil {
		return "", err
	}

	e.mu.Lock()
	if e.shutdown {
		e.mu.Unlock()
		return "", ErrShutdown
	}
	if active, ok := e.byThread[spec.ThreadID]; ok {
		e.mu.Unlock()
		return "", fmt.Errorf("%w: %s (loop %s)", ErrAlreadyActive, spec.ThreadID, active)
	}
	if spec.ID == "" {
		spec.ID = newLoopID()
	}
	if _, dup := e.runs[spec.ID]; dup {
		e.mu.Unlock()
		return "", fmt.Errorf("%w: loop id %q already exists", ErrInvalidSpec, spec.ID)
	}
	loopCtx, cancel := context.WithTimeout(ctx, spec.MaxWallClock)
	r := &run{
		state: RunState{
			Spec:       spec,
			Status:     StatusRunning,
			StartedAt:  time.Now().UTC(),
			Iterations: []IterationRecord{},
		},
		cancel: cancel,
		done:   make(chan struct{}),
	}
	e.runs[spec.ID] = r
	e.byThread[spec.ThreadID] = spec.ID
	e.mu.Unlock()

	go e.execute(loopCtx, r)
	return spec.ID, nil
}

// Cancel cooperatively cancels an active loop. The loop reports
// StatusCancelled once the in-flight hook returns.
func (e *Engine) Cancel(loopID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.runs[loopID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, loopID)
	}
	if r.state.terminal() {
		return fmt.Errorf("%w: %s (%s)", ErrNotActive, loopID, r.state.Status)
	}
	r.cancelled = true
	r.cancel()
	return nil
}

// Shutdown stops the engine: it refuses new loops, cancels every active loop
// and waits for each to emit its terminal event, honoring ctx. It returns
// ctx's error if some loops had not settled by then. It is idempotent.
func (e *Engine) Shutdown(ctx context.Context) error {
	e.mu.Lock()
	e.shutdown = true
	var waiting []*run
	for _, r := range e.runs {
		select {
		case <-r.done:
			continue // fully settled: terminal event already emitted
		default:
		}
		// A run whose status is terminal but whose done is still open is
		// mid-emit: cancelling is a no-op, but it must still be waited for so
		// its terminal event lands before the caller closes the store.
		if !r.state.terminal() {
			r.cancelled = true
			r.cancel()
		}
		waiting = append(waiting, r)
	}
	e.mu.Unlock()

	unsettled := 0
	for _, r := range waiting {
		select {
		case <-r.done:
		case <-ctx.Done():
			unsettled++
		}
	}
	if unsettled > 0 {
		return fmt.Errorf("loops: shutdown: %d loop(s) still running: %w", unsettled, ctx.Err())
	}
	return nil
}

// Get returns a snapshot of the loop.
func (e *Engine) Get(loopID string) (RunState, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.runs[loopID]
	if !ok {
		return RunState{}, false
	}
	return snapshot(r.state), true
}

// ActiveForThread returns the thread's active loop, if any.
func (e *Engine) ActiveForThread(threadID string) (RunState, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	id, ok := e.byThread[threadID]
	if !ok {
		return RunState{}, false
	}
	return snapshot(e.runs[id].state), true
}

// ActiveRuns returns snapshots of all currently active loops across all
// threads (project, standalone chat, scheduled, design, and tomte threads).
func (e *Engine) ActiveRuns() []RunState {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]RunState, 0, len(e.byThread))
	for _, id := range e.byThread {
		if r, ok := e.runs[id]; ok {
			out = append(out, snapshot(r.state))
		}
	}
	return out
}

// Wait blocks until the loop finishes or ctx is done.
func (e *Engine) Wait(ctx context.Context, loopID string) (RunState, error) {
	e.mu.Lock()
	r, ok := e.runs[loopID]
	e.mu.Unlock()
	if !ok {
		return RunState{}, fmt.Errorf("%w: %s", ErrNotFound, loopID)
	}
	select {
	case <-r.done:
		st, _ := e.Get(loopID)
		return st, nil
	case <-ctx.Done():
		st, _ := e.Get(loopID)
		return st, ctx.Err()
	}
}

func snapshot(s RunState) RunState {
	s.Iterations = append([]IterationRecord(nil), s.Iterations...)
	if s.FinishedAt != nil {
		t := *s.FinishedAt
		s.FinishedAt = &t
	}
	return s
}

// maxRetainedFinishedRuns bounds how many finished (non-active) loop runs the
// engine retains for Get/Wait lookups (P1-10). Beyond it the oldest finished
// runs (by FinishedAt) are evicted so a long-lived server's memory stays
// bounded. Active runs are never evicted.
const maxRetainedFinishedRuns = 200

// evictFinishedLocked removes the oldest finished runs beyond
// maxRetainedFinishedRuns. It must be called with e.mu held. keep is an
// optional run ID (the run being completed) that is counted but never evicted.
func (e *Engine) evictFinishedLocked(keep string) {
	type fin struct {
		id  string
		at  time.Time
		run *run
	}
	var finished []fin
	for id, r := range e.runs {
		if r.state.FinishedAt == nil {
			continue
		}
		finished = append(finished, fin{id: id, at: *r.state.FinishedAt, run: r})
	}
	if len(finished) <= maxRetainedFinishedRuns {
		return
	}
	sort.Slice(finished, func(i, j int) bool { return finished[i].at.Before(finished[j].at) })
	// Evict from oldest until the finished count is back within the cap;
	// the keep run (if present) is retained even under pressure.
	remaining := len(finished)
	for i := 0; i < len(finished) && remaining > maxRetainedFinishedRuns; i++ {
		if finished[i].id == keep {
			continue
		}
		delete(e.runs, finished[i].id)
		remaining--
	}
}

// outcome is a loop's terminal result.
type outcome struct {
	status string
	reason string
}

func done(status, reason string) *outcome { return &outcome{status, reason} }

type runner struct {
	e    *Engine
	r    *run
	ctx  context.Context
	spec Spec
	id   string
}

func (e *Engine) execute(ctx context.Context, r *run) {
	rn := &runner{e: e, r: r, ctx: ctx, spec: r.state.Spec, id: r.state.Spec.ID}
	defer r.cancel()

	rn.emit(EventStarted, 0, StatusRunning, fmt.Sprintf("%s started (max %d iterations, %s wall clock)", rn.spec.Kind, rn.spec.MaxIterations, rn.spec.MaxWallClock))

	var out *outcome
	func() {
		defer func() {
			if p := recover(); p != nil {
				out = done(StatusFailed, fmt.Sprintf("hook panic: %v", p))
			}
		}()
		switch rn.spec.Kind {
		case KindVerifyUntilGreen:
			out = rn.verifyUntilGreen()
		case KindImplementReviewFix:
			out = rn.implementReviewFix()
		case KindQueueDrain:
			out = rn.queueDrain()
		}
	}()
	if out == nil {
		out = done(StatusFailed, "loop ended without an outcome")
	}

	finished := time.Now().UTC()
	e.mu.Lock()
	r.state.Status = out.status
	r.state.Reason = out.reason
	r.state.FinishedAt = &finished
	if e.byThread[rn.spec.ThreadID] == rn.id {
		delete(e.byThread, rn.spec.ThreadID)
	}
	iter := r.state.CurrentIteration
	// P1-10: bound memory on long-lived servers — the runs map retains every
	// finished run forever otherwise. Evict the oldest finished runs (by
	// FinishedAt, the oldest first) once the finished count exceeds the cap.
	// The run's own `done` channel stays readable via r even after eviction
	// (Wait holds the entry until it settles); eviction never touches active
	// runs.
	e.evictFinishedLocked(rn.id)
	e.mu.Unlock()

	kind := EventFailed
	switch out.status {
	case StatusCompleted:
		kind = EventCompleted
	case StatusExhausted:
		kind = EventExhausted
	case StatusCancelled:
		kind = EventCancelled
	}
	rn.emit(kind, iter, out.status, out.reason)
	close(r.done)
}

func (rn *runner) emit(kind string, iter int, status, msg string) {
	if rn.e.hooks.OnEvent == nil {
		return
	}
	rn.e.hooks.OnEvent(LoopEvent{
		Kind: kind, LoopID: rn.id, ThreadID: rn.spec.ThreadID,
		Iteration: iter, Status: status, Message: msg, TS: time.Now().UTC(),
	})
}

func (rn *runner) record(iter int, phase string, passed bool, summary, errMsg string, started time.Time) {
	rec := IterationRecord{
		Iteration: iter, Phase: phase, Passed: passed, Summary: summary, Error: errMsg,
		StartedAt: started, FinishedAt: time.Now().UTC(),
	}
	rn.e.mu.Lock()
	rn.r.state.CurrentIteration = iter
	rn.r.state.Iterations = append(rn.r.state.Iterations, rec)
	rn.e.mu.Unlock()
	if rn.e.hooks.OnIteration != nil {
		rn.e.hooks.OnIteration(rn.id, rec)
	}
}

// interrupted reports a terminal outcome if the loop context is done:
// operator cancel -> cancelled, wall-clock deadline -> failed.
func (rn *runner) interrupted() (*outcome, bool) {
	err := rn.ctx.Err()
	if err == nil {
		return nil, false
	}
	rn.e.mu.Lock()
	cancelled := rn.r.cancelled
	rn.e.mu.Unlock()
	if !cancelled && errors.Is(err, context.DeadlineExceeded) {
		return done(StatusFailed, "wall-clock budget exceeded"), true
	}
	if cancelled {
		return done(StatusCancelled, "cancelled by operator"), true
	}
	return done(StatusCancelled, "cancelled: parent context done"), true
}

// iterate brackets body with iteration.started / iteration.completed events.
// body returns a non-nil outcome to end the loop.
func (rn *runner) iterate(i int, body func() (*outcome, string)) *outcome {
	if o, ok := rn.interrupted(); ok {
		return o
	}
	rn.emit(EventIterationStarted, i, StatusRunning, "")
	o, msg := body()
	status := StatusRunning
	if o != nil {
		status = o.status
		if msg == "" {
			msg = o.reason
		}
	}
	rn.emit(EventIterationCompleted, i, status, msg)
	return o
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// turn runs RunTurn and folds TurnResult.Err into err.
func (rn *runner) turn(prompt string) (TurnResult, error) {
	tr, err := rn.e.hooks.RunTurn(rn.ctx, rn.spec.ThreadID, prompt)
	if err == nil {
		err = tr.Err
	}
	return tr, err
}

// --- verify-until-green --------------------------------------------------------

func (rn *runner) verifyUntilGreen() *outcome {
	sp := rn.spec
	lastSig, streak := "", 0
	for i := 1; i <= sp.MaxIterations; i++ {
		if o := rn.iterate(i, func() (*outcome, string) {
			t0 := time.Now().UTC()
			res, err := rn.e.hooks.RunCheck(rn.ctx, sp.ThreadID, sp.VerifyCommand)
			if err != nil {
				rn.record(i, "verify", false, "", err.Error(), t0)
				if o, ok := rn.interrupted(); ok {
					return o, ""
				}
				return done(StatusFailed, "verify command error: "+err.Error()), ""
			}
			rn.record(i, "verify", res.Passed, checkSummary(res), "", t0)
			if res.Passed {
				return done(StatusCompleted, "verification passed"), ""
			}

			sig := failureSignature(res)
			if sig == lastSig {
				streak++
			} else {
				lastSig, streak = sig, 1
			}
			if streak >= sp.MaxConsecutiveFailures {
				return done(StatusFailed, fmt.Sprintf("circuit breaker: identical failure repeated %d times (exit %d)", streak, res.ExitCode)), ""
			}
			if i == sp.MaxIterations {
				return done(StatusExhausted, "max iterations reached without passing verification"), ""
			}

			t1 := time.Now().UTC()
			tr, err := rn.turn(repairPrompt(sp.Goal, sp.VerifyCommand, res))
			rn.record(i, "repair", err == nil, tr.Summary, errString(err), t1)
			if err != nil {
				if o, ok := rn.interrupted(); ok {
					return o, ""
				}
				return done(StatusFailed, "repair turn error: "+err.Error()), ""
			}
			return nil, "verification failed; repair turn completed"
		}); o != nil {
			return o
		}
	}
	return done(StatusExhausted, "max iterations reached without passing verification")
}

func checkSummary(res CheckResult) string {
	if res.Passed {
		return fmt.Sprintf("passed (exit %d)", res.ExitCode)
	}
	return fmt.Sprintf("failed (exit %d)", res.ExitCode)
}

// failureSignature normalizes a failing check into a comparable key: the exit
// code plus the first signatureChars runes of the whitespace-collapsed output.
func failureSignature(res CheckResult) string {
	out := strings.Join(strings.Fields(res.Output), " ")
	if utf8.RuneCountInString(out) > signatureChars {
		out = string([]rune(out)[:signatureChars])
	}
	return fmt.Sprintf("%d|%s", res.ExitCode, out)
}

// tailRunes returns at most n runes from the end of s, cut on a rune boundary.
func tailRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return "...[truncated]\n" + string(r[len(r)-n:])
}

func repairPrompt(goal, command string, res CheckResult) string {
	var b strings.Builder
	b.WriteString("The verification command is failing. Fix the code so it passes.\n")
	if goal != "" {
		fmt.Fprintf(&b, "Goal: %s\n", goal)
	}
	fmt.Fprintf(&b, "Command: %s\nExit code: %d\nFailing output (tail):\n```\n%s\n```\n",
		command, res.ExitCode, tailRunes(strings.TrimSpace(res.Output), MaxRepairOutputChars))
	b.WriteString("Make the minimal change that fixes the failure; do not weaken or delete the check.")
	return b.String()
}

// --- implement-review-fix ------------------------------------------------------

func (rn *runner) implementReviewFix() *outcome {
	sp := rn.spec
	review := func(i int, phase string) (ReviewResult, *outcome) {
		t0 := time.Now().UTC()
		var res ReviewResult
		var err error
		cross := rn.e.hooks.RunReviewTurn != nil && (sp.ReviewHarness != "" || sp.ReviewModel != "")
		if cross {
			// Cross-model review: the reviewer's turn runs under a per-turn
			// harness/model override; the verdict is parsed here, from the
			// turn's final text, with the same rule the server's RunReview uses.
			var tr TurnResult
			tr, err = rn.e.hooks.RunReviewTurn(rn.ctx, sp.ThreadID, ReviewTurnPrompt(sp.Goal, sp.ReviewPrompt), sp.ReviewHarness, sp.ReviewModel)
			if err == nil {
				err = tr.Err
			}
			if err != nil {
				res = ReviewResult{Err: err}
			} else {
				res = ReviewResult{Approved: ReviewApproved(tr.Summary), Feedback: tr.Summary}
			}
		} else {
			res, err = rn.e.hooks.RunReview(rn.ctx, sp.ThreadID, sp.Goal, sp.ReviewPrompt)
			if err == nil {
				err = res.Err
			}
		}
		summary := "changes requested"
		if res.Approved {
			summary = "approved"
		}
		if cross {
			summary += " (cross-model reviewer " + reviewerLabel(sp.ReviewHarness, sp.ReviewModel) + ")"
		}
		rn.record(i, phase, res.Approved, summary, errString(err), t0)
		if err != nil {
			if o, ok := rn.interrupted(); ok {
				return res, o
			}
			return res, done(StatusFailed, "review error: "+err.Error())
		}
		return res, nil
	}

	for i := 1; i <= sp.MaxIterations; i++ {
		if o := rn.iterate(i, func() (*outcome, string) {
			res, o := review(i, "review")
			if o != nil {
				return o, ""
			}
			if res.Approved {
				return done(StatusCompleted, "review approved"), ""
			}
			t1 := time.Now().UTC()
			tr, err := rn.turn(fixPrompt(sp.Goal, res.Feedback))
			rn.record(i, "fix", err == nil, tr.Summary, errString(err), t1)
			if err != nil {
				if o, ok := rn.interrupted(); ok {
					return o, ""
				}
				return done(StatusFailed, "fix turn error: "+err.Error()), ""
			}
			return nil, "review requested changes; fix turn completed"
		}); o != nil {
			return o
		}
	}

	// Budget spent on fix turns: one final review confirms the last fix.
	return rn.iterate(sp.MaxIterations, func() (*outcome, string) {
		res, o := review(sp.MaxIterations, "final-review")
		if o != nil {
			return o, ""
		}
		if res.Approved {
			return done(StatusCompleted, "review approved after final fix"), ""
		}
		return done(StatusExhausted, "max iterations reached without review approval"), ""
	})
}

// reviewerLabel renders the cross-model reviewer as harness/model, omitting
// whichever half is unset.
func reviewerLabel(harness, model string) string {
	switch {
	case harness != "" && model != "":
		return harness + "/" + model
	case harness != "":
		return harness
	}
	return model
}

var (
	// reviewVerdictRE: the verdict marker must open the (markdown-stripped)
	// first non-empty line.
	reviewVerdictRE = regexp.MustCompile(`(?i)^(?:APPROVED|NO_ISSUES)\b`)
	// reviewNegationRE: contradictory phrasing on the verdict line vetoes it
	// ("APPROVED — NOT YET", "APPROVED? NO, CHANGES REQUESTED").
	reviewNegationRE = regexp.MustCompile(`(?i)\b(?:NOT|CANNOT|CAN'T|DON'T|DOESN'T|CHANGES\s+REQUESTED|REJECTED?)\b|\bNO,`)
)

// ReviewApproved reports whether a reviewer's final text carries the verdict
// marker. Only the first non-empty line counts: after stripping leading
// markdown decoration (# * _ > ` - and blanks) it must start with APPROVED or
// NO_ISSUES (whole word, case-insensitive) and carry no negating phrasing on
// that line. A marker buried in later prose or quoted code never approves.
func ReviewApproved(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		line = strings.TrimLeft(line, "#*_>`- \t\r")
		if !reviewVerdictRE.MatchString(line) {
			return false
		}
		return !reviewNegationRE.MatchString(line)
	}
	return false
}

// ReviewTurnPrompt is the prompt a reviewer turn is given: goal, optional
// operator review instructions, and the verdict-marker contract.
func ReviewTurnPrompt(goal, custom string) string {
	var b strings.Builder
	b.WriteString("Review the work in this worktree")
	if strings.TrimSpace(goal) != "" {
		fmt.Fprintf(&b, " against this goal:\n%s\n", strings.TrimSpace(goal))
	} else {
		b.WriteString(" against the operator's requests in this thread.\n")
	}
	if strings.TrimSpace(custom) != "" {
		fmt.Fprintf(&b, "\nReview instructions:\n%s\n", strings.TrimSpace(custom))
	}
	b.WriteString("\nDo not modify any files. Begin your final verdict with APPROVED or NO_ISSUES if the work is clean; ")
	b.WriteString("otherwise list each concrete fix required, one per line.")
	return b.String()
}

func fixPrompt(goal, feedback string) string {
	var b strings.Builder
	b.WriteString("A review of your work found problems. Fix every finding below.\n")
	if goal != "" {
		fmt.Fprintf(&b, "Goal: %s\n", goal)
	}
	fb := strings.TrimSpace(feedback)
	if fb == "" {
		fb = "(the reviewer did not give details; re-check the work against the goal)"
	}
	fmt.Fprintf(&b, "Review feedback:\n%s\n", fb)
	return b.String()
}

// --- queue-drain ---------------------------------------------------------------

func (rn *runner) queueDrain() *outcome {
	sp := rn.spec
	for i := 1; i <= sp.MaxIterations; i++ {
		if o := rn.iterate(i, func() (*outcome, string) {
			item, err := rn.e.hooks.NextQueueItem(rn.ctx, sp.ThreadID)
			if err != nil {
				if o, ok := rn.interrupted(); ok {
					return o, ""
				}
				return done(StatusFailed, "queue error: "+err.Error()), ""
			}
			if item == nil {
				return done(StatusCompleted, "queue empty"), ""
			}
			t0 := time.Now().UTC()
			tr, err := rn.turn(item.Content)
			summary := tr.Summary
			if summary == "" {
				summary = "item " + item.ID
			}
			rn.record(i, "queue", err == nil, summary, errString(err), t0)
			if err != nil {
				if o, ok := rn.interrupted(); ok {
					return o, ""
				}
				if sp.StopOnError {
					return done(StatusFailed, fmt.Sprintf("item %s failed: %v", item.ID, err)), ""
				}
				return nil, fmt.Sprintf("item %s failed (continuing): %v", item.ID, err)
			}
			return nil, "item " + item.ID + " processed"
		}); o != nil {
			return o
		}
	}

	// Budget spent: probe once to tell "drained exactly" from "items remain".
	if o, ok := rn.interrupted(); ok {
		return o
	}
	item, err := rn.e.hooks.NextQueueItem(rn.ctx, sp.ThreadID)
	if err != nil {
		if o, ok := rn.interrupted(); ok {
			return o
		}
		return done(StatusFailed, "queue error: "+err.Error())
	}
	if item == nil {
		return done(StatusCompleted, "queue empty")
	}
	return done(StatusExhausted, fmt.Sprintf("max iterations reached; queue not empty (item %s left unprocessed)", item.ID))
}
