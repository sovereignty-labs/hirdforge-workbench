package agent

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestToolRetryCancellation pins the Drill-Sergeant #4 P2: the 2s tool-retry
// backoff must honor ctx, so a cancelled turn exits immediately instead of
// sleeping through the retry window.
func TestToolRetryCancellation(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("create-pr", `{"repo":"repo","head":"agent/x"}`),
		stubContent("never reached when the turn is cancelled mid-retry"),
	)
	deps := harnessDeps(srv)
	deps.MaxToolRounds = 6
	deps.MaxToolRetries = 3
	pr := &alwaysFailPRTool{}
	deps.Reg.Register(pr)
	deps.Workspace = t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond) // mid retry backoff
		cancel()
	}()

	start := time.Now()
	proc := NewConversationProcessor(deps)
	_, err := proc(ctx, "sess-retry-cancel", "task-retry-cancel",
		"Open the PR.", nil, nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected the cancelled turn to return an error")
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("error = %v, want a context-canceled error", err)
	}
	// One first attempt + up to 3 backoffs: an uncancelled run would sleep
	// ~6s before the stub answers the second round; a cancelled one must not.
	if elapsed > 3*time.Second {
		t.Errorf("turn took %v — the retry backoff ignored ctx", elapsed)
	}
	if !logs.hasLogMsg("tool_retry_cancelled") {
		t.Error("expected a tool_retry_cancelled log from the ctx-aware backoff")
	}
}
