package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStreamToolRoundAssemblesSplitToolCalls proves a tool round streams
// visible text as it arrives and concatenates tool-call argument fragments.
func TestStreamToolRoundAssemblesSplitToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`data: {"choices":[{"delta":{"content":"<think>hidden</think>Reading "}}]}`,
			`data: {"choices":[{"delta":{"content":"the file."}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_read","type":"function","function":{"name":"read","arguments":"{\"pa"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"a.go\"}"}}]}}]}`,
			"data: [DONE]",
		}
		for _, c := range chunks {
			_, _ = w.Write([]byte(c + "\n\n"))
		}
	}))
	t.Cleanup(srv.Close)

	var seen []string
	resp, err := streamToolRound(context.Background(),
		[]Message{{Role: "user", Content: "look"}}, nil, srv.URL, "qwen", "", "", 0,
		func(delta string) bool {
			seen = append(seen, delta)
			return true
		})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if strings.Join(seen, "") != "Reading the file." {
		t.Fatalf("visible deltas = %q, want the answer without the think span", strings.Join(seen, ""))
	}
	if len(resp.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(resp.Choices))
	}
	msg := resp.Choices[0].Message
	if len(msg.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v, want one assembled read", msg.ToolCalls)
	}
	got := msg.ToolCalls[0]
	if got.ID != "call_read" || got.Function.Name != "read" || got.Function.Arguments != `{"path":"a.go"}` {
		t.Fatalf("assembled call = %+v", got)
	}
	if !strings.Contains(msg.Content, "<think>") {
		t.Fatal("assembled content must keep the raw stream, including the think span")
	}
}

// TestStreamToolRoundsEmitsNarrationBeforeTools proves the session event
// order: the tool round's prose arrives before the tool result, and the
// stopping turn is the answer (no second generation).
func TestStreamToolRoundsEmitsNarrationBeforeTools(t *testing.T) {
	srv := newStubInferenceServer(t,
		stubResponse{
			content: "Reading the file first.",
			toolCalls: []ToolCall{{
				ID: "call_repeat-probe", Type: "function",
				Function: ToolCallFunction{Name: "repeat-probe", Arguments: "{}"},
			}},
		},
		stubContent("The file is updated."),
	)
	probe := &repeatProbeTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
	deps.Workspace = t.TempDir()
	deps.StreamToolRounds = true
	deps.Completion = "none"
	var got []Event
	deps.Events = func(ev Event) { got = append(got, ev) }

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-stream", "", "edit the file", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out != "The file is updated." {
		t.Fatalf("output = %q, want the stopping turn", out)
	}
	var kinds []string
	narrationAt, toolEndAt := -1, -1
	for i, ev := range got {
		kinds = append(kinds, string(ev.Kind))
		if ev.Kind == EventTextDelta && strings.Contains(ev.Text, "Reading the file first.") {
			narrationAt = i
		}
		if ev.Kind == EventToolEnd {
			toolEndAt = i
		}
	}
	if narrationAt < 0 || toolEndAt < 0 || narrationAt > toolEndAt {
		t.Fatalf("narration index %d, tool_end index %d, kinds %v", narrationAt, toolEndAt, kinds)
	}
	if srv.callCount() != 2 {
		t.Fatalf("inference calls = %d, want 2", srv.callCount())
	}
}
