package agent

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

func turnWithToolRounds(rounds, outputChars int) []Message {
	msgs := []Message{
		{Role: "system", Content: "system prompt"},
		{Role: "user", Content: "Refactor the loader."},
	}
	for i := 0; i < rounds; i++ {
		id := fmt.Sprintf("call_%d", i)
		msgs = append(msgs,
			Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Type: "function", Function: ToolCallFunction{Name: "read", Arguments: `{"path":"f.go"}`}}}},
			Message{Role: "tool", ToolCallID: id, Content: strings.Repeat("x", outputChars)})
	}
	return msgs
}

// Old tool output is what gets dropped; the conversation's shape, the
// request, and the newest rounds are untouched.
func TestElideOldToolOutputs(t *testing.T) {
	msgs := turnWithToolRounds(10, 10_000)
	before := messagesChars(msgs)
	budget := before / 2

	out, n := elideOldToolOutputs(context.Background(), msgs, budget, "workbench", "s", "")
	if n == 0 || messagesChars(out) > budget {
		t.Fatalf("elided %d outputs, size %d -> %d, want at most %d", n, before, messagesChars(out), budget)
	}
	if len(out) != len(msgs) {
		t.Fatalf("message count changed %d -> %d: structure must be kept", len(msgs), len(out))
	}
	for i := range msgs {
		if out[i].Role != msgs[i].Role || out[i].ToolCallID != msgs[i].ToolCallID || len(out[i].ToolCalls) != len(msgs[i].ToolCalls) {
			t.Fatalf("message %d changed shape: %+v -> %+v", i, msgs[i], out[i])
		}
	}
	if out[0].Content != "system prompt" || out[1].Content != "Refactor the loader." {
		t.Fatal("the system prompt or the request was altered")
	}
	// The newest messages are whole.
	for i := len(out) - elideKeepRecent; i < len(out); i++ {
		if out[i].Content != msgs[i].Content {
			t.Fatalf("recent message %d was elided", i)
		}
	}
	// Oldest first, and the note says what happened.
	if !strings.HasPrefix(out[3].Content, elidedPrefix) || !strings.Contains(out[3].Content, "10000 characters") {
		t.Fatalf("oldest tool output = %q, want the dropped-output note", out[3].Content)
	}
	// The caller's slice is not modified.
	if strings.HasPrefix(msgs[3].Content, elidedPrefix) {
		t.Fatal("the input messages were modified in place")
	}
	// Idempotent once under budget; and a no-op with no budget.
	if _, again := elideOldToolOutputs(context.Background(), out, budget, "workbench", "s", ""); again != 0 {
		t.Fatalf("a conversation already under budget was elided again (%d)", again)
	}
	if _, off := elideOldToolOutputs(context.Background(), msgs, 0, "workbench", "s", ""); off != 0 {
		t.Fatal("budget 0 must do nothing")
	}
}

type bigOutputTool struct{ calls int64 }

func (t *bigOutputTool) Name() string                  { return "big" }
func (t *bigOutputTool) Description() string           { return "test-only tool with a large output" }
func (t *bigOutputTool) Parameters() map[string]string { return map[string]string{"n": "step"} }
func (t *bigOutputTool) Execute(map[string]interface{}) toolpkg.ToolResult {
	atomic.AddInt64(&t.calls, 1)
	return toolpkg.ToolResult{Output: strings.Repeat("y", 20_000)}
}

// A provider that rejects the prompt as too long does not end the turn:
// old tool output is dropped and the call is made again.
func TestContextLengthErrorShrinksAndRetries(t *testing.T) {
	responses := []stubResponse{}
	for i := 0; i < 8; i++ {
		responses = append(responses, stubToolCall("big", fmt.Sprintf(`{"n":"%d"}`, i)))
	}
	responses = append(responses,
		stubHTTPError(400, `{"error":{"message":"This model's maximum context length is 8192 tokens","code":"context_length_exceeded"}}`),
		stubContent("Finished after the window was trimmed."),
	)
	srv := newStubInferenceServer(t, responses...)
	deps := harnessDeps(srv)
	deps.Completion = "none"
	deps.MaxToolRounds = 20
	deps.Reg.Register(&bigOutputTool{})
	deps.Workspace = t.TempDir()

	var kinds []string
	ctx := WithDegradeSink(context.Background(), func(kind string, _ map[string]interface{}) { kinds = append(kinds, kind) })
	out, err := NewConversationProcessor(deps)(ctx, "sess-overflow", "task-overflow", "Do eight steps.", nil, nil)
	if err != nil {
		t.Fatalf("the turn failed on a context-length error it could have recovered from: %v", err)
	}
	if !strings.Contains(out, "Finished after the window was trimmed.") {
		t.Fatalf("final = %q, want the reply from the retried call", out)
	}
	joined := strings.Join(kinds, ",")
	for _, want := range []string{"context_overflow_retry", "tool_outputs_elided"} {
		if !strings.Contains(joined, want) {
			t.Errorf("degrades = %v, want %s", kinds, want)
		}
	}
	if !srv.anyRequestContains(elidedPrefix) {
		t.Fatal("the retried request did not carry the dropped-output note")
	}
}

// With nothing left to drop, the provider's error stands.
func TestContextLengthErrorWithNothingToDropStillFails(t *testing.T) {
	srv := newStubInferenceServer(t,
		stubHTTPError(400, `{"error":{"message":"context_length_exceeded"}}`),
	)
	deps := harnessDeps(srv)
	deps.Completion = "none"
	deps.MaxToolRounds = 5
	deps.Workspace = t.TempDir()
	if _, err := NewConversationProcessor(deps)(context.Background(), "sess-nodrop", "task-nodrop", "Hello.", nil, nil); err == nil {
		t.Fatal("expected the context-length error to surface when there is no tool output to drop")
	}
}
