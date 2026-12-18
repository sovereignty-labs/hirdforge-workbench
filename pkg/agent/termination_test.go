package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestTerminationReasonValidAndDistinct(t *testing.T) {
	seen := map[TerminationReason]bool{}
	for _, r := range allTerminationReasons {
		if !r.Valid() {
			t.Errorf("reason %q not reported Valid()", r)
		}
		if r.String() == "" {
			t.Errorf("reason has empty string value")
		}
		if seen[r] {
			t.Errorf("duplicate reason in allTerminationReasons: %q", r)
		}
		seen[r] = true
	}
	if TerminationReason("definitely_not_a_reason").Valid() {
		t.Error("unknown reason should not be Valid()")
	}
}

func TestIsContextLengthError(t *testing.T) {
	positives := []string{
		"openai: This model's maximum context length is 8192 tokens",
		"error code 400: context_length_exceeded",
		"the prompt is too long for the context window",
		"input is too long",
		"please reduce the length of the messages",
	}
	for _, msg := range positives {
		if !isContextLengthError(errors.New(msg)) {
			t.Errorf("expected context-length detection for: %q", msg)
		}
	}
	negatives := []string{
		"connection refused",
		"500 internal server error",
		"model not found",
		"",
	}
	for _, msg := range negatives {
		if isContextLengthError(errors.New(msg)) {
			t.Errorf("did not expect context-length detection for: %q", msg)
		}
	}
	if isContextLengthError(nil) {
		t.Error("nil error must not be a context-length error")
	}
}

func TestClassifyInferenceError(t *testing.T) {
	cases := []struct {
		name   string
		ctxErr error
		err    error
		want   TerminationReason
	}{
		{"canceled context", context.Canceled, errors.New("request canceled"), TerminationContextCanceled},
		{"deadline exceeded", context.DeadlineExceeded, errors.New("timeout"), TerminationContextCanceled},
		{"wrapped canceled err", nil, fmt.Errorf("call failed: %w", context.Canceled), TerminationContextCanceled},
		{"context length", nil, errors.New("maximum context length is 8192 tokens"), TerminationContextExhaustion},
		{"generic backend error", nil, errors.New("502 bad gateway"), TerminationInferenceError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classifyInferenceError(c.ctxErr, c.err); got != c.want {
				t.Errorf("classifyInferenceError(%v, %v) = %q, want %q", c.ctxErr, c.err, got, c.want)
			}
		})
	}
}

func TestClassifyModelTurn(t *testing.T) {
	if got := classifyModelTurn("Here is the PR: #42"); got != TerminationCompleted {
		t.Errorf("non-empty content should be completed, got %q", got)
	}
	for _, blank := range []string{"", "   ", "\n\t  \n"} {
		if got := classifyModelTurn(blank); got != TerminationNoActionableOutput {
			t.Errorf("blank content %q should be no_actionable_output, got %q", blank, got)
		}
	}
}

func TestToolCallSignature(t *testing.T) {
	a := toolCallSignature("git-clone", `{"repo":"hirdforge"}`)
	b := toolCallSignature("  git-clone ", `  {"repo":"hirdforge"}  `)
	if a != b {
		t.Errorf("signatures should ignore surrounding whitespace: %q vs %q", a, b)
	}
	if toolCallSignature("git-clone", `{"repo":"a"}`) == toolCallSignature("git-clone", `{"repo":"b"}`) {
		t.Error("different arguments must yield different signatures")
	}
	if toolCallSignature("tool-a", `{}`) == toolCallSignature("tool-b", `{}`) {
		t.Error("different tool names must yield different signatures")
	}
}

func TestHasRepeatedToolCallLoop(t *testing.T) {
	sig := func(args string) string { return toolCallSignature("list-issues", args) }
	same := sig(`{"repo":"x"}`)

	cases := []struct {
		name      string
		history   []string
		threshold int
		want      bool
	}{
		{"empty history", nil, repeatedToolCallThreshold, false},
		{"below threshold", []string{same, same}, repeatedToolCallThreshold, false},
		{"one short of threshold", []string{same, same, same}, repeatedToolCallThreshold, false},
		{"exactly threshold identical", []string{same, same, same, same}, repeatedToolCallThreshold, true},
		{"threshold identical at tail", []string{sig(`{"a":1}`), same, same, same, same}, repeatedToolCallThreshold, true},
		{"last differs", []string{same, same, same, sig(`{"repo":"y"}`)}, repeatedToolCallThreshold, false},
		{"interleaved not consecutive", []string{same, sig(`{"o":1}`), same, same}, repeatedToolCallThreshold, false},
		{"blank last", []string{"", "", "", ""}, repeatedToolCallThreshold, false},
		{"threshold below 2 disabled", []string{same, same}, 1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hasRepeatedToolCallLoop(c.history, c.threshold); got != c.want {
				t.Errorf("hasRepeatedToolCallLoop(%v, %d) = %v, want %v", c.history, c.threshold, got, c.want)
			}
		})
	}
}

func TestStreamTerminationFields(t *testing.T) {
	fields := streamTerminationFields("inference-host", "qwen", "sess-1", "task-9", "emit_content", nil)
	if fields["phase"] != "streaming" {
		t.Errorf("phase = %v, want streaming", fields["phase"])
	}
	if fields["stage"] != "emit_content" {
		t.Errorf("stage = %v, want emit_content", fields["stage"])
	}
	for k, want := range map[string]string{"agent": "inference-host", "model": "qwen", "session_id": "sess-1", "task_id": "task-9"} {
		if fields[k] != want {
			t.Errorf("field %q = %v, want %q", k, fields[k], want)
		}
	}

	// extra is merged in (e.g. backend error detail).
	withErr := streamTerminationFields("inference-host", "qwen", "s", "t", "stream_error", map[string]interface{}{"stream_error": "boom"})
	if withErr["stream_error"] != "boom" {
		t.Errorf("extra field not merged: %v", withErr["stream_error"])
	}
	if withErr["phase"] != "streaming" {
		t.Error("extra must not clobber phase")
	}
}

func TestTerminationLogLevel(t *testing.T) {
	errorLevel := []TerminationReason{TerminationInferenceError, TerminationContextExhaustion, TerminationStallFatal}
	for _, r := range errorLevel {
		if got := TerminationLogLevel(r); got != "error" {
			t.Errorf("reason %q expected error level, got %q", r, got)
		}
	}
	warnLevel := []TerminationReason{
		TerminationMaxTurns, TerminationMaxToolCalls, TerminationRepeatedToolCall,
		TerminationNoActionableOutput, TerminationToolErrorsExhausted, TerminationContextCanceled,
	}
	for _, r := range warnLevel {
		if got := TerminationLogLevel(r); got != "warn" {
			t.Errorf("reason %q expected warn level, got %q", r, got)
		}
	}
	if got := TerminationLogLevel(TerminationCompleted); got != "info" {
		t.Errorf("completed should log at info, got %q", got)
	}
}
