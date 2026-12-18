package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Token-usage telemetry tests (PR: adoption of docs/proposals/matador-agent-layer.md
// §8 gate — the bench needs a per-task token number). The loop must accumulate the
// `usage` block of every inference call it makes and log one task_usage record per
// task, so a runner or operator can compare prompt cost across runs mechanically.
// Telemetry only: nothing in the loop reads these numbers back, and a server that
// omits usage must not break the run.

// stubUsage decorates a stub response with a usage block.
func stubUsage(r stubResponse, prompt, completion int) stubResponse {
	r.usage = &UsageInfo{PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion}
	return r
}

// usageEntries returns the task_usage records in order.
func usageEntries(logs *logCapture) []map[string]interface{} {
	var out []map[string]interface{}
	for _, rec := range logs.entries() {
		if rec["msg"] == "task_usage" {
			out = append(out, rec)
		}
	}
	return out
}

// TestTaskUsageAccumulatesAcrossCalls drives the real processor through two
// inference calls (a tool turn, then the final report), each carrying a usage
// block, and asserts the per-task total is the sum of both.
func TestTaskUsageAccumulatesAcrossCalls(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubUsage(stubToolCall("repeat-probe", `{}`), 100, 10),
		stubUsage(stubContent("NOOP: nothing needed doing."), 200, 30),
	)
	probe := &repeatProbeTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(probe)
	deps.Workspace = t.TempDir()

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-usage", "task-1", "please do the task", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out == "" {
		t.Fatal("expected non-empty final content")
	}

	entries := usageEntries(logs)
	if len(entries) != 1 {
		t.Fatalf("expected exactly one task_usage record, got %d", len(entries))
	}
	e := entries[0]
	if got := e["prompt_tokens"]; got != float64(300) {
		t.Errorf("task_usage prompt_tokens = %v, want 300", got)
	}
	if got := e["completion_tokens"]; got != float64(40) {
		t.Errorf("task_usage completion_tokens = %v, want 40", got)
	}
	if got := e["total_tokens"]; got != float64(340) {
		t.Errorf("task_usage total_tokens = %v, want 340", got)
	}
	if e["task_id"] != "task-1" {
		t.Errorf("task_usage task_id = %v, want task-1", e["task_id"])
	}
}

// TestTaskUsageAbsentIsZeroAndNotFatal proves a server that omits the usage block
// entirely does not break the run: the task still completes and the task_usage
// record is present with zero totals (the absence is visible, not silent).
func TestTaskUsageAbsentIsZeroAndNotFatal(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t, stubContent("NOOP: nothing needed doing."))
	proc := NewConversationProcessor(harnessDeps(srv))
	_, err := proc(context.Background(), "sess-usage-zero", "task-2", "please do the task", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	entries := usageEntries(logs)
	if len(entries) != 1 {
		t.Fatalf("expected exactly one task_usage record, got %d", len(entries))
	}
	if entries[0]["total_tokens"] != float64(0) {
		t.Errorf("task_usage total_tokens = %v, want 0 when the server omits usage", entries[0]["total_tokens"])
	}
}

// TestStreamChatCompletionsEmitsUsageEvent proves the streaming path asks the
// server for usage (stream_options.include_usage) and surfaces the final-chunk
// usage as a dedicated event the loop can accumulate.
func TestStreamChatCompletionsEmitsUsageEvent(t *testing.T) {
	var gotRequest []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		gotRequest = buf
		w.Header().Set("Content-Type", "text/event-stream")
		fl := bufio.NewWriter(w)
		fmt.Fprintln(fl, `data: {"choices":[{"delta":{"content":"Hel"}}]}`)
		fmt.Fprintln(fl, `data: {"choices":[{"delta":{"content":"lo"}}]}`)
		fmt.Fprintln(fl, `data: {"choices":[{"delta":{}}],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}}`)
		fmt.Fprintln(fl, "data: [DONE]")
		_ = fl.Flush()
	}))
	t.Cleanup(srv.Close)

	var contents []string
	var usage *UsageInfo
	for evt := range streamChatCompletionsWithContext(context.Background(),
		[]Message{{Role: "user", Content: "hi"}}, nil, srv.URL, "qwen", "", "", 0) {
		if evt.Err != nil {
			t.Fatalf("stream error: %v", evt.Err)
		}
		if evt.Usage != nil {
			usage = evt.Usage
		}
		if evt.Content != "" {
			contents = append(contents, evt.Content)
		}
	}
	if len(contents) != 2 || contents[0] != "Hel" || contents[1] != "lo" {
		t.Fatalf("streamed content = %v, want [Hel lo]", contents)
	}
	if usage == nil || usage.PromptTokens != 11 || usage.CompletionTokens != 2 || usage.TotalTokens != 13 {
		t.Fatalf("usage event = %+v, want {11 2 13}", usage)
	}

	var req chatRequest
	if err := json.Unmarshal(gotRequest, &req); err != nil {
		t.Fatalf("request not decodable: %v", err)
	}
	if req.StreamOptions == nil || !req.StreamOptions.IncludeUsage {
		t.Errorf("streaming request must set stream_options.include_usage; got %+v", req.StreamOptions)
	}
}
