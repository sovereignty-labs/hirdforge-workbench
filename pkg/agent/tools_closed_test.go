package agent

import (
	"context"
	"sync/atomic"
	"testing"
)

// The round limit is final. After the loop says "limit reached" the model is
// asked for a handoff with tools disabled — but it can still write a tool
// call as text, and the text paths execute what they find. Nothing may run
// after the limit, and the caller is told the turn ended abnormally.
func TestNoToolRunsAfterTheRoundLimit(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("noop", `{"n":"1"}`),
		stubToolCall("noop", `{"n":"2"}`),
		// The handoff turn, streamed with tools disabled: prose plus a tool
		// call written as text.
		stubContent("Two steps done. <tool_call><function=noop><parameter=n>3</parameter></function></tool_call>"),
		// The follow-up calls that a text tool call triggers carry the tool
		// definitions again: the model asks for a fourth step.
		stubToolCall("noop", `{"n":"4"}`),
		stubContent("Two steps done; one remains."),
	)
	srv.streamFinal = true
	tool := &fakeNoopTool{}
	deps := harnessDeps(srv)
	deps.Completion = "none"
	deps.MaxToolRounds = 2
	deps.Reg.Register(tool)
	deps.Workspace = t.TempDir()
	var reported []TerminationReason
	deps.OnAbnormalExit = func(r TerminationReason) { reported = append(reported, r) }

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-closed", "task-closed", "Do three steps.", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !logs.hasTerminationReason(TerminationMaxTurns) {
		t.Fatalf("expected max_turns; reasons: %v", logs.TerminationReasons())
	}
	if got := atomic.LoadInt64(&tool.calls); got != 2 {
		t.Fatalf("the tool ran %d times with a 2-round limit; nothing may run after the limit", got)
	}
	if len(reported) != 1 || reported[0] != TerminationMaxTurns {
		t.Fatalf("OnAbnormalExit calls = %v, want exactly one max_turns_reached", reported)
	}
}

// A turn the model finishes on its own is not reported as abnormal.
func TestNormalFinishIsNotReportedAbnormal(t *testing.T) {
	srv := newStubInferenceServer(t,
		stubToolCall("noop", `{"n":"1"}`),
		stubContent("Done."),
	)
	deps := harnessDeps(srv)
	deps.Completion = "none"
	deps.MaxToolRounds = 10
	deps.Reg.Register(&fakeNoopTool{})
	deps.Workspace = t.TempDir()
	called := false
	deps.OnAbnormalExit = func(TerminationReason) { called = true }

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-normal", "task-normal", "Do one step.", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if called {
		t.Fatal("OnAbnormalExit was called for a turn the model finished itself")
	}
}

// A tool call whose arguments are not JSON is not run with made-up
// arguments: the model is told what was wrong, and the degrade is reported.
func TestMalformedToolArgumentsAreRefusedLoudly(t *testing.T) {
	srv := newStubInferenceServer(t,
		stubToolCall("noop", `{"n": "1"`), // truncated JSON
		stubToolCall("noop", ``),          // no arguments at all is fine
		stubContent("Done."),
	)
	tool := &fakeNoopTool{}
	deps := harnessDeps(srv)
	deps.Completion = "none"
	deps.MaxToolRounds = 10
	deps.Reg.Register(tool)
	deps.Workspace = t.TempDir()

	var kinds []string
	ctx := WithDegradeSink(context.Background(), func(kind string, fields map[string]interface{}) {
		kinds = append(kinds, kind)
		if kind == "tool_args_malformed" && fields["tool"] != "noop" {
			t.Errorf("tool_args_malformed fields = %v, want the tool name", fields)
		}
	})
	proc := NewConversationProcessor(deps)
	if _, err := proc(ctx, "sess-malformed", "task-malformed", "Do it.", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := atomic.LoadInt64(&tool.calls); got != 1 {
		t.Fatalf("the tool ran %d times; want 1 (the malformed call must not run, the empty-arguments call must)", got)
	}
	found := false
	for _, k := range kinds {
		if k == "tool_args_malformed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("degrade kinds = %v, want tool_args_malformed", kinds)
	}
	if !srv.anyRequestContains("its arguments were not valid JSON") {
		t.Fatal("the model was not told why the call did not run")
	}
}
