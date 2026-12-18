package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCompletionNoneSkipsTheGate(t *testing.T) {
	if completionGateEngaged("none", true, "Please create a PR for the fix.", "s") {
		t.Fatal("completion none must not engage the PR gate")
	}
	if completionGateEngaged("review", false, "looks fine", "s") != true {
		t.Fatal("review completion must still gate a prose-only turn")
	}
	if !completionGateEngaged("", true, "Please create a PR for the fix.", "s") {
		t.Fatal("empty completion must still gate a PR request after tool calls")
	}
	if completionGateEngaged("", true, "Just tell me how the code looks", "s") {
		t.Fatal("empty completion must not gate a plain question")
	}
	if completionGateEngaged("pr", true, "Please create a PR for the fix.", "s") != true {
		t.Fatal("pr completion must keep the harness gate")
	}
}

// TestCompletionNoneReturnsTheAnswer proves a workbench-shaped session
// (Completion none) finishes on the model's prose. The same prompt with an
// empty completion exhausts the gate — that path stays TestE2ECompletionGateFailure.
func TestCompletionNoneReturnsTheAnswer(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("repeat-probe", `{}`),
		stubContent("I reviewed the code but have nothing conclusive to report."),
	)
	probe := &repeatProbeTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.StreamToolRounds = true
	deps.MaxToolRounds = maxCompletionNudges + 4

	const userRequest = "Please create a PR for the fix."
	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-none", "", userRequest, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if atomic.LoadInt64(&probe.calls) == 0 {
		t.Fatal("expected the probe tool to run")
	}
	if strings.Contains(out, "FAILED: completion gate exhausted") {
		t.Fatalf("completion none must not exhaust the gate, got %q", out)
	}
	if !strings.Contains(out, "nothing conclusive") {
		t.Fatalf("final content = %q, want the model's answer", out)
	}
	if logs.hasLogMsg("completion_gate_failed") {
		t.Fatal("completion none logged completion_gate_failed")
	}
	// The answer was the streamed stopping turn. No tools-disabled regeneration.
	if srv.callCount() != 2 {
		t.Fatalf("inference calls = %d, want 2 (tool round + answer)", srv.callCount())
	}
	if logs.hasLogMsg("continue_work_nudge") {
		t.Fatal("a finished answer must not send the continue nudge")
	}
}

// TestCompletionNoneContinuesUnfinishedWork is the flash2 stop: tools had
// already run, then a status line ("Now measuring…") arrived with no tool
// call. One nudge keeps the turn going. The following plain answer finishes
// it, and the PR gate stays off.
func TestCompletionNoneContinuesUnfinishedWork(t *testing.T) {
	logs := captureLogs(t)
	const status = "Hard evidence found: Grafana 12.2.1 and distributed log aggregation are live. Now measuring the details that go in FACTS.md rows."
	const answer = "FACTS.md now lists Grafana 12.2.1 and distributed log aggregation."
	srv := newStubInferenceServer(t,
		stubToolCall("repeat-probe", `{}`),
		stubContent(status),
		stubContent(answer),
	)
	probe := &repeatProbeTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.StreamToolRounds = true
	deps.MaxToolRounds = maxCompletionNudges + 4

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-continue", "", "measure grafana and prometheus", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if atomic.LoadInt64(&probe.calls) != 1 {
		t.Fatalf("probe calls = %d, want 1", probe.calls)
	}
	if strings.Contains(out, "FAILED") {
		t.Fatalf("continue nudge must not invent a FAILED marker, got %q", out)
	}
	if out != status+"\n\n"+answer {
		t.Fatalf("final content = %q", out)
	}
	if srv.callCount() != 3 {
		t.Fatalf("inference calls = %d, want 3 (tool, status, answer)", srv.callCount())
	}
	if !logs.hasLogMsg("continue_work_nudge") {
		t.Fatal("expected continue_work_nudge")
	}
	if logs.hasLogMsg("completion_gate_failed") || logs.hasLogMsg("completion_nudge_sent") {
		t.Fatal("continue nudge must not engage the PR gate")
	}
	req, ok := srv.lastRequest()
	if !ok {
		t.Fatal("no inference request captured")
	}
	nudges := 0
	for _, m := range req.Messages {
		if m.Role == "user" && m.Content == continueWorkNudge() {
			nudges++
		}
		if strings.Contains(m.Content, "create-pr") || strings.Contains(m.Content, "FAILED:") {
			t.Fatalf("nudge history contains a PR/FAILED instruction: %q", m.Content)
		}
	}
	if nudges != 1 {
		t.Fatalf("nudge copies in the last request = %d, want 1", nudges)
	}
}

// TestCompletionNoneContinuesACutOffTable is the fast stop on t_10: the
// answer ended on a one-line table header. One nudge finishes the table.
func TestCompletionNoneContinuesACutOffTable(t *testing.T) {
	logs := captureLogs(t)
	const cut = "## What's waiting\n\n| Item |"
	const answer = "| Item | Call |\n|---|---|\n| Grafana row | measure it, then write FACTS.md |"
	srv := newStubInferenceServer(t,
		stubToolCall("repeat-probe", `{}`),
		stubContent(cut),
		stubContent(answer),
	)
	probe := &repeatProbeTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.StreamToolRounds = true
	deps.MaxToolRounds = maxCompletionNudges + 4

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-cutoff", "", "where were we", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out != cut+"\n\n"+answer {
		t.Fatalf("final content = %q", out)
	}
	if srv.callCount() != 3 {
		t.Fatalf("inference calls = %d, want 3 (tool, cut-off, finished table)", srv.callCount())
	}
	if !logs.hasLogMsg("continue_work_nudge") {
		t.Fatal("expected continue_work_nudge")
	}
}

// TestCompletionNoneContinuesOnLength proves a budget cut is unfinished even
// when the prose is a closed sentence. The next prose stops the turn, and
// the chat request carries the completion budget.
func TestCompletionNoneContinuesOnLength(t *testing.T) {
	logs := captureLogs(t)
	const cut = "The picture is complete."
	const answer = "The picture is complete. The five rows are alpha, beta, gamma, delta, and epsilon."
	srv := newStubInferenceServer(t,
		stubToolCall("repeat-probe", `{}`),
		stubResponse{content: cut, finishReason: "length"},
		stubContent(answer),
	)
	probe := &repeatProbeTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.StreamToolRounds = true
	deps.MaxCompletionTokens = 8192
	deps.MaxToolRounds = maxCompletionNudges + 4

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-length", "", "where were we", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out != cut+"\n\n"+answer {
		t.Fatalf("final content = %q", out)
	}
	if srv.callCount() != 3 {
		t.Fatalf("inference calls = %d, want 3 (tool, length cut, finished answer)", srv.callCount())
	}
	if !logs.hasLogMsg("continue_work_nudge") {
		t.Fatal("expected continue_work_nudge")
	}
	for i := 0; i < srv.callCount(); i++ {
		req := srv.requestAt(i)
		if req.MaxTokens != 8192 {
			t.Fatalf("request %d max_tokens = %d, want 8192", i, req.MaxTokens)
		}
	}
}

func TestChatRequestOmitsZeroMaxTokens(t *testing.T) {
	body, err := json.Marshal(chatRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "max_tokens") {
		t.Fatalf("zero max tokens must be omitted, body = %s", body)
	}
}

// TestCompletionNoneOneNudgeThenStops proves a second status line is the
// answer. The loop does not keep nudging until the round cap.
func TestCompletionNoneOneNudgeThenStops(t *testing.T) {
	const first = "Now measuring the details that go in FACTS.md rows."
	const second = "Now checking one more dashboard, then I will stop."
	srv := newStubInferenceServer(t,
		stubToolCall("repeat-probe", `{}`),
		stubContent(first),
		stubContent(second),
	)
	probe := &repeatProbeTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.StreamToolRounds = true
	deps.MaxToolRounds = maxCompletionNudges + 4

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-once", "", "measure grafana and prometheus", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out != first+"\n\n"+second {
		t.Fatalf("final content = %q", out)
	}
	if srv.callCount() != 3 {
		t.Fatalf("inference calls = %d, want 3 (one nudge, then stop)", srv.callCount())
	}
}
