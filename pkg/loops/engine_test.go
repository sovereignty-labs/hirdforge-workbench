package loops

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder collects events and iteration records race-safely.
type recorder struct {
	mu     sync.Mutex
	events []LoopEvent
	iters  []IterationRecord
}

func (r *recorder) onEvent(ev LoopEvent) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}
func (r *recorder) onIter(_ string, rec IterationRecord) {
	r.mu.Lock()
	r.iters = append(r.iters, rec)
	r.mu.Unlock()
}
func (r *recorder) kinds() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.events))
	for i, e := range r.events {
		out[i] = e.Kind
	}
	return out
}

func runToEnd(t *testing.T, e *Engine, spec Spec) RunState {
	t.Helper()
	id, err := e.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := e.Wait(ctx, id)
	if err != nil {
		t.Fatalf("Wait: %v (state %+v)", err, st)
	}
	return st
}

func TestLoopValidateSpecDefaultsAndCaps(t *testing.T) {
	s := Spec{ThreadID: "t1", Kind: KindVerifyUntilGreen, VerifyCommand: "go test ./..."}
	if err := ValidateSpec(&s); err != nil {
		t.Fatal(err)
	}
	if s.MaxIterations != 3 || s.MaxWallClock != 15*time.Minute || s.MaxConsecutiveFailures != 2 {
		t.Fatalf("defaults = %+v", s)
	}
	for kind, want := range map[string]int{KindImplementReviewFix: 2, KindQueueDrain: 10} {
		s := Spec{ThreadID: "t", Kind: kind}
		if err := ValidateSpec(&s); err != nil || s.MaxIterations != want {
			t.Fatalf("%s: err=%v max=%d want %d", kind, err, s.MaxIterations, want)
		}
	}

	bad := map[string]Spec{
		"no thread":        {Kind: KindQueueDrain},
		"unknown kind":     {ThreadID: "t", Kind: "nope"},
		"no verify cmd":    {ThreadID: "t", Kind: KindVerifyUntilGreen},
		"verify cap":       {ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "x", MaxIterations: 11},
		"review cap":       {ThreadID: "t", Kind: KindImplementReviewFix, MaxIterations: 7},
		"queue cap":        {ThreadID: "t", Kind: KindQueueDrain, MaxIterations: 21},
		"wall cap":         {ThreadID: "t", Kind: KindQueueDrain, MaxWallClock: 61 * time.Minute},
		"negative iters":   {ThreadID: "t", Kind: KindQueueDrain, MaxIterations: -1},
		"negative breaker": {ThreadID: "t", Kind: KindQueueDrain, MaxConsecutiveFailures: -1},
	}
	for name, sp := range bad {
		sp := sp
		if err := ValidateSpec(&sp); !errors.Is(err, ErrInvalidSpec) {
			t.Errorf("%s: err = %v, want ErrInvalidSpec", name, err)
		}
	}
	if sp := NewSpec("t", KindQueueDrain); !sp.StopOnError {
		t.Fatal("NewSpec must default StopOnError true")
	}
}

func TestLoopVerifyPassesFirstTry(t *testing.T) {
	rec := &recorder{}
	turns := 0
	e := NewEngine(Hooks{
		RunCheck: func(context.Context, string, string) (CheckResult, error) {
			return CheckResult{Passed: true}, nil
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { turns++; return TurnResult{}, nil },
		OnEvent: rec.onEvent, OnIteration: rec.onIter,
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "make test"})
	if st.Status != StatusCompleted || st.Reason != "verification passed" || turns != 0 {
		t.Fatalf("state = %+v turns=%d", st, turns)
	}
	want := []string{EventStarted, EventIterationStarted, EventIterationCompleted, EventCompleted}
	if got := rec.kinds(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if st.FinishedAt == nil || len(st.Iterations) != 1 || len(rec.iters) != 1 {
		t.Fatalf("iterations = %+v / %+v", st.Iterations, rec.iters)
	}
	if _, active := e.ActiveForThread("t"); active {
		t.Fatal("finished loop still active")
	}
}

func TestLoopVerifyRepairsThenPasses(t *testing.T) {
	var prompts []string
	calls := 0
	e := NewEngine(Hooks{
		RunCheck: func(_ context.Context, _, cmd string) (CheckResult, error) {
			calls++
			if calls < 3 {
				return CheckResult{ExitCode: 1, Output: "failure number " + string(rune('0'+calls))}, nil
			}
			return CheckResult{Passed: true}, nil
		},
		RunTurn: func(_ context.Context, _, p string) (TurnResult, error) {
			prompts = append(prompts, p)
			return TurnResult{Summary: "patched"}, nil
		},
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "make test", MaxIterations: 5})
	if st.Status != StatusCompleted || calls != 3 || len(prompts) != 2 {
		t.Fatalf("state=%+v calls=%d prompts=%d", st, calls, len(prompts))
	}
	for _, want := range []string{"make test", "Exit code: 1", "failure number 1"} {
		if !strings.Contains(prompts[0], want) {
			t.Errorf("repair prompt missing %q:\n%s", want, prompts[0])
		}
	}
}

func TestLoopVerifyRepairPromptTailBounded(t *testing.T) {
	big := strings.Repeat("a", 10000) + "THE-END"
	var prompt string
	e := NewEngine(Hooks{
		RunCheck: func(context.Context, string, string) (CheckResult, error) {
			return CheckResult{ExitCode: 2, Output: big}, nil
		},
		RunTurn: func(_ context.Context, _, p string) (TurnResult, error) { prompt = p; return TurnResult{}, nil },
	})
	runToEnd(t, e, Spec{ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "x", MaxConsecutiveFailures: 5})
	if !strings.Contains(prompt, "THE-END") {
		t.Fatal("prompt must keep the tail of the output")
	}
	if n := strings.Count(prompt, "a"); n > MaxRepairOutputChars+50 {
		t.Fatalf("output not bounded: %d a's", n)
	}
}

func TestLoopVerifyCircuitBreaker(t *testing.T) {
	turns := 0
	e := NewEngine(Hooks{
		RunCheck: func(context.Context, string, string) (CheckResult, error) {
			return CheckResult{ExitCode: 1, Output: "  same   error \n"}, nil
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { turns++; return TurnResult{}, nil },
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "x", MaxIterations: 10})
	if st.Status != StatusFailed || !strings.Contains(st.Reason, "circuit breaker") {
		t.Fatalf("state = %+v", st)
	}
	if turns != 1 || len(st.Iterations) != 3 { // verify, repair, verify -> trip
		t.Fatalf("turns=%d iterations=%d", turns, len(st.Iterations))
	}
}

func TestLoopVerifyExhaustedWithVaryingFailures(t *testing.T) {
	calls, turns := 0, 0
	e := NewEngine(Hooks{
		RunCheck: func(context.Context, string, string) (CheckResult, error) {
			calls++
			return CheckResult{ExitCode: 1, Output: "different failure " + strings.Repeat("x", calls)}, nil
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { turns++; return TurnResult{}, nil },
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "x", MaxIterations: 3})
	if st.Status != StatusExhausted || calls != 3 || turns != 2 {
		t.Fatalf("state=%+v calls=%d turns=%d", st, calls, turns)
	}
	if st.Reason != "max iterations reached without passing verification" {
		t.Fatalf("reason = %q", st.Reason)
	}
}

func TestLoopVerifyHookErrorsFailLoudly(t *testing.T) {
	e := NewEngine(Hooks{
		RunCheck: func(context.Context, string, string) (CheckResult, error) { return CheckResult{}, errors.New("boom") },
		RunTurn:  func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "x"})
	if st.Status != StatusFailed || !strings.Contains(st.Reason, "boom") || st.Iterations[0].Error != "boom" {
		t.Fatalf("state = %+v", st)
	}

	e2 := NewEngine(Hooks{
		RunCheck: func(context.Context, string, string) (CheckResult, error) {
			return CheckResult{ExitCode: 1, Output: "x"}, nil
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) {
			return TurnResult{Err: errors.New("turn died")}, nil
		},
	})
	st = runToEnd(t, e2, Spec{ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "x"})
	if st.Status != StatusFailed || !strings.Contains(st.Reason, "turn died") {
		t.Fatalf("state = %+v", st)
	}
}

func TestLoopReviewFixApprovedAfterFix(t *testing.T) {
	reviews := 0
	var fixPrompt string
	e := NewEngine(Hooks{
		RunReview: func(_ context.Context, _, goal, _ string) (ReviewResult, error) {
			reviews++
			if reviews == 1 {
				return ReviewResult{Feedback: "missing nil check"}, nil
			}
			return ReviewResult{Approved: true}, nil
		},
		RunTurn: func(_ context.Context, _, p string) (TurnResult, error) { fixPrompt = p; return TurnResult{}, nil },
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindImplementReviewFix, Goal: "add feature"})
	if st.Status != StatusCompleted || reviews != 2 {
		t.Fatalf("state=%+v reviews=%d", st, reviews)
	}
	if !strings.Contains(fixPrompt, "missing nil check") || !strings.Contains(fixPrompt, "add feature") {
		t.Fatalf("fix prompt = %q", fixPrompt)
	}
}

func TestLoopReviewFixFinalReviewThenExhausted(t *testing.T) {
	reviews, turns := 0, 0
	e := NewEngine(Hooks{
		RunReview: func(context.Context, string, string, string) (ReviewResult, error) {
			reviews++
			return ReviewResult{Feedback: "still bad"}, nil
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { turns++; return TurnResult{}, nil },
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindImplementReviewFix, MaxIterations: 2})
	// 2 reviews + 2 fixes + 1 final confirming review.
	if st.Status != StatusExhausted || reviews != 3 || turns != 2 {
		t.Fatalf("state=%+v reviews=%d turns=%d", st, reviews, turns)
	}
	if last := st.Iterations[len(st.Iterations)-1]; last.Phase != "final-review" {
		t.Fatalf("last record = %+v", last)
	}
}

func TestLoopReviewFixFinalReviewApproves(t *testing.T) {
	reviews := 0
	e := NewEngine(Hooks{
		RunReview: func(context.Context, string, string, string) (ReviewResult, error) {
			reviews++
			return ReviewResult{Approved: reviews == 3, Feedback: "nit"}, nil
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindImplementReviewFix, MaxIterations: 2})
	if st.Status != StatusCompleted || reviews != 3 {
		t.Fatalf("state=%+v reviews=%d", st, reviews)
	}
}

func TestLoopReviewErrorFails(t *testing.T) {
	e := NewEngine(Hooks{
		RunReview: func(context.Context, string, string, string) (ReviewResult, error) {
			return ReviewResult{Err: errors.New("reviewer unavailable")}, nil
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindImplementReviewFix})
	if st.Status != StatusFailed || !strings.Contains(st.Reason, "reviewer unavailable") {
		t.Fatalf("state = %+v", st)
	}
}

func queueOf(items ...string) func(context.Context, string) (*QueueItem, error) {
	var mu sync.Mutex
	q := append([]string(nil), items...)
	return func(context.Context, string) (*QueueItem, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(q) == 0 {
			return nil, nil
		}
		it := &QueueItem{ID: "q" + q[0], Content: q[0]}
		q = q[1:]
		return it, nil
	}
}

func TestLoopQueueDrainCompletes(t *testing.T) {
	var got []string
	e := NewEngine(Hooks{
		NextQueueItem: queueOf("a", "b"),
		RunTurn: func(_ context.Context, _, p string) (TurnResult, error) {
			got = append(got, p)
			return TurnResult{}, nil
		},
	})
	st := runToEnd(t, e, NewSpec("t", KindQueueDrain))
	if st.Status != StatusCompleted || st.Reason != "queue empty" || strings.Join(got, ",") != "a,b" {
		t.Fatalf("state=%+v got=%v", st, got)
	}
}

func TestLoopQueueDrainExactlyMaxIsCompleted(t *testing.T) {
	e := NewEngine(Hooks{
		NextQueueItem: queueOf("a", "b"),
		RunTurn:       func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	sp := NewSpec("t", KindQueueDrain)
	sp.MaxIterations = 2
	if st := runToEnd(t, e, sp); st.Status != StatusCompleted {
		t.Fatalf("state = %+v", st)
	}
}

func TestLoopQueueDrainExhausted(t *testing.T) {
	e := NewEngine(Hooks{
		NextQueueItem: queueOf("a", "b", "c"),
		RunTurn:       func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	sp := NewSpec("t", KindQueueDrain)
	sp.MaxIterations = 2
	st := runToEnd(t, e, sp)
	if st.Status != StatusExhausted || !strings.Contains(st.Reason, "qc") {
		t.Fatalf("state = %+v (reason must name the unprocessed item)", st)
	}
}

func TestLoopQueueDrainStopOnError(t *testing.T) {
	for _, stop := range []bool{true, false} {
		turns := 0
		e := NewEngine(Hooks{
			NextQueueItem: queueOf("a", "b"),
			RunTurn: func(context.Context, string, string) (TurnResult, error) {
				turns++
				if turns == 1 {
					return TurnResult{}, errors.New("bad item")
				}
				return TurnResult{}, nil
			},
		})
		sp := NewSpec("t", KindQueueDrain)
		sp.StopOnError = stop
		st := runToEnd(t, e, sp)
		if stop && (st.Status != StatusFailed || turns != 1) {
			t.Fatalf("stop=true: state=%+v turns=%d", st, turns)
		}
		if !stop && (st.Status != StatusCompleted || turns != 2) {
			t.Fatalf("stop=false: state=%+v turns=%d", st, turns)
		}
	}
}

func TestLoopOneActivePerThread(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 2)
	e := NewEngine(Hooks{
		NextQueueItem: func(ctx context.Context, _ string) (*QueueItem, error) {
			started <- struct{}{}
			select {
			case <-release:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	id, err := e.Start(context.Background(), NewSpec("t1", KindQueueDrain))
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if _, err := e.Start(context.Background(), NewSpec("t1", KindQueueDrain)); !errors.Is(err, ErrAlreadyActive) {
		t.Fatalf("second start err = %v, want ErrAlreadyActive", err)
	}
	if st, ok := e.ActiveForThread("t1"); !ok || st.Status != StatusRunning || st.Spec.ID != id {
		t.Fatalf("ActiveForThread = %+v %v", st, ok)
	}
	// A different thread is independent.
	id2, err := e.Start(context.Background(), NewSpec("t2", KindQueueDrain))
	if err != nil {
		t.Fatalf("other thread: %v", err)
	}
	close(release)
	for _, lid := range []string{id, id2} {
		if st, err := e.Wait(context.Background(), lid); err != nil || st.Status != StatusCompleted {
			t.Fatalf("wait %s: %+v %v", lid, st, err)
		}
	}
	// Thread is free again.
	if _, err := e.Start(context.Background(), NewSpec("t1", KindQueueDrain)); err != nil {
		t.Fatalf("restart after finish: %v", err)
	}
}

func TestLoopCancel(t *testing.T) {
	rec := &recorder{}
	started := make(chan struct{})
	e := NewEngine(Hooks{
		RunCheck: func(ctx context.Context, _, _ string) (CheckResult, error) {
			close(started)
			<-ctx.Done()
			return CheckResult{}, ctx.Err()
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
		OnEvent: rec.onEvent,
	})
	id, err := e.Start(context.Background(), Spec{ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "x"})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if err := e.Cancel(id); err != nil {
		t.Fatal(err)
	}
	st, err := e.Wait(context.Background(), id)
	if err != nil || st.Status != StatusCancelled {
		t.Fatalf("state=%+v err=%v", st, err)
	}
	if k := rec.kinds(); k[len(k)-1] != EventCancelled {
		t.Fatalf("events = %v", k)
	}
	if err := e.Cancel(id); !errors.Is(err, ErrNotActive) {
		t.Fatalf("re-cancel err = %v", err)
	}
	if err := e.Cancel("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown cancel err = %v", err)
	}
}

func TestLoopWallClockBudget(t *testing.T) {
	e := NewEngine(Hooks{
		RunCheck: func(ctx context.Context, _, _ string) (CheckResult, error) {
			<-ctx.Done()
			return CheckResult{}, ctx.Err()
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "x", MaxWallClock: 30 * time.Millisecond})
	if st.Status != StatusFailed || st.Reason != "wall-clock budget exceeded" {
		t.Fatalf("state = %+v", st)
	}
}

func TestLoopParentContextCancelIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	e := NewEngine(Hooks{
		NextQueueItem: func(c context.Context, _ string) (*QueueItem, error) {
			close(started)
			<-c.Done()
			return nil, c.Err()
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	id, _ := e.Start(ctx, NewSpec("t", KindQueueDrain))
	<-started
	cancel()
	st, _ := e.Wait(context.Background(), id)
	if st.Status != StatusCancelled {
		t.Fatalf("state = %+v", st)
	}
}

func TestLoopHookPanicFailsLoudly(t *testing.T) {
	e := NewEngine(Hooks{
		NextQueueItem: func(context.Context, string) (*QueueItem, error) { panic("kaboom") },
		RunTurn:       func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	st := runToEnd(t, e, NewSpec("t", KindQueueDrain))
	if st.Status != StatusFailed || !strings.Contains(st.Reason, "kaboom") {
		t.Fatalf("state = %+v", st)
	}
	if _, active := e.ActiveForThread("t"); active {
		t.Fatal("panicked loop must release the thread")
	}
}

func TestLoopStartRejectsMissingHooksAndBadSpec(t *testing.T) {
	e := NewEngine(Hooks{})
	if _, err := e.Start(context.Background(), NewSpec("t", KindQueueDrain)); !errors.Is(err, ErrMissingHook) {
		t.Fatalf("err = %v", err)
	}
	if _, err := e.Start(context.Background(), Spec{Kind: KindQueueDrain}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("err = %v", err)
	}
	if _, ok := e.Get("nope"); ok {
		t.Fatal("Get of unknown id")
	}
	if _, err := e.Wait(context.Background(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestLoopWaitHonorsContext(t *testing.T) {
	e := NewEngine(Hooks{
		NextQueueItem: func(ctx context.Context, _ string) (*QueueItem, error) { <-ctx.Done(); return nil, ctx.Err() },
		RunTurn:       func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	id, _ := e.Start(context.Background(), NewSpec("t", KindQueueDrain))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := e.Wait(ctx, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	_ = e.Cancel(id)
	_, _ = e.Wait(context.Background(), id)
}

// Race detector workout: many threads, concurrent Get/Active/Cancel readers.
func TestLoopConcurrentRuns(t *testing.T) {
	e := NewEngine(Hooks{
		NextQueueItem: queueOf(), // always empty
		RunTurn:       func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
		OnEvent:       func(LoopEvent) {},
		OnIteration:   func(string, IterationRecord) {},
	})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			thread := "t" + string(rune('a'+i))
			id, err := e.Start(context.Background(), NewSpec(thread, KindQueueDrain))
			if err != nil {
				t.Errorf("start: %v", err)
				return
			}
			for j := 0; j < 20; j++ {
				e.Get(id)
				e.ActiveForThread(thread)
			}
			if st, err := e.Wait(context.Background(), id); err != nil || st.Status != StatusCompleted {
				t.Errorf("wait: %+v %v", st, err)
			}
		}(i)
	}
	wg.Wait()
}

func TestLoopSnapshotIsACopy(t *testing.T) {
	e := NewEngine(Hooks{
		RunCheck: func(context.Context, string, string) (CheckResult, error) { return CheckResult{Passed: true}, nil },
		RunTurn:  func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindVerifyUntilGreen, VerifyCommand: "x"})
	st.Iterations[0].Summary = "mutated"
	again, _ := e.Get(st.Spec.ID)
	if again.Iterations[0].Summary == "mutated" {
		t.Fatal("Get must return a copy")
	}
}

// P1-2: Shutdown cancels every active loop, waits for each terminal event,
// and refuses new loops afterwards.
func TestLoopEngineShutdownCancelsAndWaits(t *testing.T) {
	rec := &recorder{}
	hooks := Hooks{
		RunCheck: func(ctx context.Context, _, _ string) (CheckResult, error) {
			<-ctx.Done()
			return CheckResult{}, ctx.Err()
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
		OnEvent: rec.onEvent,
	}
	e := NewEngine(hooks)
	var ids []string
	for _, th := range []string{"t1", "t2"} {
		id, err := e.Start(context.Background(), Spec{ThreadID: th, Kind: KindVerifyUntilGreen, VerifyCommand: "true"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	for _, id := range ids {
		st, _ := e.Get(id)
		if st.Status != StatusCancelled {
			t.Errorf("loop %s status = %s, want cancelled", id, st.Status)
		}
	}
	// Terminal events were delivered before Shutdown returned.
	cancelled := 0
	for _, k := range rec.kinds() {
		if k == EventCancelled {
			cancelled++
		}
	}
	if cancelled != 2 {
		t.Fatalf("loop.cancelled events = %d, want 2 (%v)", cancelled, rec.kinds())
	}
	// No new loops after shutdown.
	if _, err := e.Start(context.Background(), Spec{ThreadID: "t3", Kind: KindVerifyUntilGreen, VerifyCommand: "true"}); !errors.Is(err, ErrShutdown) {
		t.Fatalf("Start after Shutdown err = %v, want ErrShutdown", err)
	}
	// Idempotent.
	if err := e.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

// A hook that ignores cancellation makes Shutdown report the unsettled loop
// when ctx expires — bounded, never a hang, never silent.
func TestLoopEngineShutdownHonorsContext(t *testing.T) {
	stuck := make(chan struct{})
	entered := make(chan struct{})
	e := NewEngine(Hooks{
		RunCheck: func(context.Context, string, string) (CheckResult, error) {
			close(entered)
			<-stuck
			return CheckResult{Passed: true}, nil
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	defer close(stuck)
	if _, err := e.Start(context.Background(), Spec{ThreadID: "t1", Kind: KindVerifyUntilGreen, VerifyCommand: "true"}); err != nil {
		t.Fatal(err)
	}
	<-entered // the loop is inside the uncancellable hook
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := e.Shutdown(ctx)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "1 loop(s) still running") {
		t.Fatalf("Shutdown err = %v, want deadline error naming the unsettled loop", err)
	}
}

// --- cross-model review (review_harness / review_model) --------------------------

func TestLoopCrossModelReviewUsesRunReviewTurn(t *testing.T) {
	var mu sync.Mutex
	var reviewCalls []string
	var turnPrompts []string
	reviewN := 0
	e := NewEngine(Hooks{
		RunReview: func(context.Context, string, string, string) (ReviewResult, error) {
			t.Error("RunReview must not run when a cross-model reviewer is configured")
			return ReviewResult{}, nil
		},
		RunReviewTurn: func(_ context.Context, thread, prompt, h, m string) (TurnResult, error) {
			mu.Lock()
			defer mu.Unlock()
			reviewN++
			reviewCalls = append(reviewCalls, thread+"|"+h+"|"+m)
			if !strings.Contains(prompt, "add feature") {
				t.Errorf("review prompt lacks goal: %q", prompt)
			}
			if reviewN == 1 {
				return TurnResult{Summary: "missing nil check"}, nil
			}
			return TurnResult{Summary: "approved - looks good"}, nil
		},
		RunTurn: func(_ context.Context, _, p string) (TurnResult, error) {
			mu.Lock()
			defer mu.Unlock()
			turnPrompts = append(turnPrompts, p)
			return TurnResult{}, nil
		},
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindImplementReviewFix, Goal: "add feature",
		ReviewHarness: "  codex ", ReviewModel: " gpt-x "})
	if st.Status != StatusCompleted || st.Spec.ReviewHarness != "codex" || st.Spec.ReviewModel != "gpt-x" {
		t.Fatalf("state = %+v", st)
	}
	if len(reviewCalls) != 2 || reviewCalls[0] != "t|codex|gpt-x" || reviewCalls[1] != "t|codex|gpt-x" {
		t.Fatalf("review calls = %v", reviewCalls)
	}
	// The fix turn is the primary harness's (RunTurn) and carries the feedback.
	if len(turnPrompts) != 1 || !strings.Contains(turnPrompts[0], "missing nil check") {
		t.Fatalf("RunTurn prompts = %v", turnPrompts)
	}
	var sawCross bool
	for _, it := range st.Iterations {
		if it.Phase == "review" && strings.Contains(it.Summary, "cross-model reviewer codex/gpt-x") {
			sawCross = true
		}
	}
	if !sawCross {
		t.Fatalf("no iteration noted the cross-model reviewer: %+v", st.Iterations)
	}
}

func TestLoopCrossModelReviewErrorFailsLoudly(t *testing.T) {
	e := NewEngine(Hooks{
		RunReview: func(context.Context, string, string, string) (ReviewResult, error) { return ReviewResult{}, nil },
		RunReviewTurn: func(context.Context, string, string, string, string) (TurnResult, error) {
			return TurnResult{}, errors.New("reviewer model unavailable")
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
	})
	st := runToEnd(t, e, Spec{ThreadID: "t", Kind: KindImplementReviewFix, ReviewModel: "m"})
	if st.Status != StatusFailed || !strings.Contains(st.Reason, "reviewer model unavailable") {
		t.Fatalf("state = %+v", st)
	}
}

func TestLoopReviewFallsBackToRunReview(t *testing.T) {
	cases := map[string]struct {
		spec Spec
		hook bool
	}{
		"hook nil":      {Spec{ThreadID: "t", Kind: KindImplementReviewFix, ReviewModel: "m"}, false},
		"no override":   {Spec{ThreadID: "t", Kind: KindImplementReviewFix}, true},
		"blank trimmed": {Spec{ThreadID: "t", Kind: KindImplementReviewFix, ReviewHarness: "  ", ReviewModel: " "}, true},
	}
	for name, tc := range cases {
		tc := tc
		t.Run(name, func(t *testing.T) {
			reviews := 0
			hooks := Hooks{
				RunReview: func(context.Context, string, string, string) (ReviewResult, error) {
					reviews++
					return ReviewResult{Approved: true}, nil
				},
				RunTurn: func(context.Context, string, string) (TurnResult, error) { return TurnResult{}, nil },
			}
			if tc.hook {
				hooks.RunReviewTurn = func(context.Context, string, string, string, string) (TurnResult, error) {
					t.Error("RunReviewTurn must not run")
					return TurnResult{}, nil
				}
			}
			st := runToEnd(t, NewEngine(hooks), tc.spec)
			if st.Status != StatusCompleted || reviews != 1 {
				t.Fatalf("state=%+v reviews=%d", st, reviews)
			}
			if got := st.Iterations[0].Summary; got != "approved" {
				t.Fatalf("summary = %q, want plain %q", got, "approved")
			}
		})
	}
}

func TestLoopValidateSpecReviewerOnlyForImplementReviewFix(t *testing.T) {
	for _, kind := range []string{KindVerifyUntilGreen, KindQueueDrain} {
		for _, sp := range []Spec{
			{ThreadID: "t", Kind: kind, VerifyCommand: "x", ReviewModel: "m"},
			{ThreadID: "t", Kind: kind, VerifyCommand: "x", ReviewHarness: "h"},
		} {
			sp := sp
			if err := ValidateSpec(&sp); !errors.Is(err, ErrInvalidSpec) || !strings.Contains(err.Error(), "only apply to implement-review-fix") {
				t.Errorf("%s: err = %v, want ErrInvalidSpec naming implement-review-fix", kind, err)
			}
		}
		// Whitespace-only is "unset", not an error.
		sp := Spec{ThreadID: "t", Kind: kind, VerifyCommand: "x", ReviewModel: "  "}
		if err := ValidateSpec(&sp); err != nil {
			t.Errorf("%s blank reviewer: %v", kind, err)
		}
	}
	bad := map[string]Spec{
		"long model":      {ThreadID: "t", Kind: KindImplementReviewFix, ReviewModel: strings.Repeat("a", 129)},
		"long harness":    {ThreadID: "t", Kind: KindImplementReviewFix, ReviewHarness: strings.Repeat("é", 129)},
		"control in mod":  {ThreadID: "t", Kind: KindImplementReviewFix, ReviewModel: "a\nb"},
		"control in harn": {ThreadID: "t", Kind: KindImplementReviewFix, ReviewHarness: "a\x00"},
	}
	for name, sp := range bad {
		sp := sp
		if err := ValidateSpec(&sp); !errors.Is(err, ErrInvalidSpec) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	ok := Spec{ThreadID: "t", Kind: KindImplementReviewFix, ReviewModel: strings.Repeat("a", 128)}
	if err := ValidateSpec(&ok); err != nil {
		t.Errorf("128-char model rejected: %v", err)
	}
}

func TestLoopReviewApprovedAnchoredToVerdictLine(t *testing.T) {
	cases := []struct {
		name string
		text string
		want bool
	}{
		{"bare approved", "APPROVED", true},
		{"lowercase", "approved", true},
		{"bold with trailer", "**APPROVED** — looks clean", true},
		{"heading no_issues then body", "## NO_ISSUES\nAll checks pass.", true},
		{"blockquote", "> APPROVED", true},
		{"leading blank lines", "\n\n  APPROVED\nrest", true},
		{"backtick and dash", "- `NO_ISSUES`", true},
		{"approved punctuation", "APPROVED.", true},

		{"empty", "", false},
		{"whitespace only", " \n\t\n", false},
		{"not approved", "NOT APPROVED", false},
		{"bold not approved", "This is **NOT APPROVED**", false},
		{"cannot be approved", "cannot be approved until fixed", false},
		{"previously approved", "the previously approved design is violated", false},
		{"LGTM is not a marker", "LGTM", false},
		{"approved-ish word", "APPROVEDX looks fine", false},
		{"marker only in later line", "Found a nil deref in foo.go.\nAPPROVED", false},
		{"quoted code after feedback", "Fix the guard:\n```\nstatus = \"APPROVED\"\n```", false},
		{"approved yet negated", "APPROVED — NOT YET", false},
		{"approved with changes requested", "APPROVED? NO, CHANGES REQUESTED", false},
		{"approved rejected", "Approved but rejected by lint", false},
		{"do not approve", "DO NOT APPROVE this", false},
	}
	for _, c := range cases {
		if got := ReviewApproved(c.text); got != c.want {
			t.Errorf("%s: ReviewApproved(%q) = %v, want %v", c.name, c.text, got, c.want)
		}
	}
}
