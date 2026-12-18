package loops

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestLoopFinishedRunsAreCapped pins P1-10 (Wave 3.6): the engine retains at
// most maxRetainedFinishedRuns finished runs; completing a new run evicts the
// oldest finished ones so a long-lived server's memory stays bounded. Active
// runs are never evicted, and the completing run is always retained.
func TestLoopFinishedRunsAreCapped(t *testing.T) {
	e := NewEngine(Hooks{
		RunCheck: func(context.Context, string, string) (CheckResult, error) {
			return CheckResult{Passed: true}, nil
		},
		RunTurn: func(context.Context, string, string) (TurnResult, error) {
			return TurnResult{}, nil
		},
	})
	defer e.Shutdown(context.Background())

	// Seed the map with more than 2x the cap of synthetic finished runs with
	// strictly increasing finish times, then complete one real run: eviction
	// must bring the total back within the cap (and must not stop halfway
	// when len(finished) > 2*maxRetainedFinishedRuns).
	closedDone := make(chan struct{})
	close(closedDone)

	total := maxRetainedFinishedRuns + 250
	e.mu.Lock()
	now := time.Now()
	for i := 0; i < total; i++ {
		at := now.Add(time.Duration(i) * time.Millisecond)
		e.runs[fmt.Sprintf("synthetic-%03d", i)] = &run{
			state: RunState{Status: StatusCompleted, FinishedAt: &at},
			done:  closedDone,
		}
	}
	e.mu.Unlock()

	spec := NewSpec("t1", KindVerifyUntilGreen)
	spec.VerifyCommand = "true"
	st := runToEnd(t, e, spec)
	id := st.Spec.ID

	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.runs) > maxRetainedFinishedRuns {
		t.Errorf("retained %d finished runs, want <= %d", len(e.runs), maxRetainedFinishedRuns)
	}
	if _, ok := e.runs[id]; !ok {
		t.Error("the completing run was evicted; it must be retained")
	}
	// The oldest synthetic runs went first.
	if _, ok := e.runs["synthetic-000"]; ok {
		t.Error("oldest finished run was not evicted")
	}
	if _, ok := e.runs[fmt.Sprintf("synthetic-%03d", total-1)]; !ok {
		t.Error("newest synthetic runs should survive the eviction")
	}
}

// TestLoopEvictionKeepsActiveRuns pins the active-run guard directly: a run
// still in flight (FinishedAt == nil) is never touched by eviction, even when
// the finished count is far over the cap.
func TestLoopEvictionKeepsActiveRuns(t *testing.T) {
	e := NewEngine(Hooks{})
	defer e.Shutdown(context.Background())

	closedDone := make(chan struct{})
	close(closedDone)

	activeDone := make(chan struct{})
	var closeActiveOnce sync.Once

	e.mu.Lock()
	now := time.Now()
	for i := 0; i < maxRetainedFinishedRuns+10; i++ {
		at := now.Add(time.Duration(i) * time.Millisecond)
		e.runs[fmt.Sprintf("old-%03d", i)] = &run{
			state: RunState{Status: StatusCompleted, FinishedAt: &at},
			done:  closedDone,
		}
	}
	e.runs["active"] = &run{
		state:  RunState{Status: StatusRunning},
		cancel: func() { closeActiveOnce.Do(func() { close(activeDone) }) },
		done:   activeDone,
	}
	e.mu.Unlock()

	e.mu.Lock()
	e.evictFinishedLocked("active")
	n := len(e.runs)
	_, activeStill := e.runs["active"]
	e.mu.Unlock()

	if !activeStill {
		t.Fatal("active run was evicted; it must never be")
	}
	if n > maxRetainedFinishedRuns+1 {
		t.Errorf("retained %d runs, want <= cap+1", n)
	}
}
