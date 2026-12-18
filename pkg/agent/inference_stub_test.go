package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// This file is the first deterministic stub-inference harness for agent runtime
// tests. It stands up an OpenAI/Ollama-compatible HTTP server that returns
// scripted responses in order, so agent inference behavior (content, tool calls,
// repeated tool calls, empty output, context-length errors) can be driven
// without a live model, GPU, or network. It is test-only (compiled solely under
// `go test`) and adds no production code paths.

// stubResponse is one scripted reply from the deterministic inference stub.
// Each agent inference call consumes the next queued response in order.
type stubResponse struct {
	// status is the HTTP status to return; 0 means 200 OK.
	status int
	// errorBody is returned verbatim when status is non-2xx, so the agent
	// surfaces it as an inference error (used for context-length style failures).
	errorBody string
	// content and toolCalls populate the assistant Message of a 200 response.
	content   string
	toolCalls []ToolCall
	// usage, when set, is echoed in the response's `usage` block so token
	// telemetry paths can be exercised deterministically.
	usage *UsageInfo
	// noChoices returns a 200 with an empty choices array (the "model returned
	// no choices" case).
	noChoices bool
	// finishReason is the OpenAI finish_reason ("stop", "length"). Empty
	// omits the field.
	finishReason string
}

// stubContent scripts a normal assistant Message with text content.
func stubContent(content string) stubResponse { return stubResponse{content: content} }

// stubEmpty scripts a 200 response whose assistant content is empty (the
// "no actionable output" case).
func stubEmpty() stubResponse { return stubResponse{content: ""} }

// stubNoChoices scripts a 200 response with no choices at all.
func stubNoChoices() stubResponse { return stubResponse{noChoices: true} }

// stubToolCall scripts a single assistant tool call with the given name and raw
// JSON arguments.
func stubToolCall(name, arguments string) stubResponse {
	return stubResponse{toolCalls: []ToolCall{{
		ID:       "call_" + name,
		Type:     "function",
		Function: ToolCallFunction{Name: name, Arguments: arguments},
	}}}
}

// stubHTTPError scripts a non-2xx HTTP response with a raw error body.
func stubHTTPError(status int, body string) stubResponse {
	return stubResponse{status: status, errorBody: body}
}

// stubContextLengthError scripts the kind of 400 an OpenAI-compatible backend
// returns when the prompt exceeds the model's context window.
func stubContextLengthError() stubResponse {
	return stubHTTPError(http.StatusBadRequest,
		`{"error":{"Message":"This model's maximum context length is 8192 tokens. Please reduce the length of the messages.","type":"invalid_request_error","code":"context_length_exceeded"}}`)
}

// stub wire types: a minimal encoding of the /v1/chat/completions response shape
// that the production chatResponse decoder reads.
type stubChatWire struct {
	Choices []stubChoiceWire `json:"choices"`
	Usage   *UsageInfo       `json:"usage,omitempty"`
}

type stubChoiceWire struct {
	Message      stubMessageWire `json:"Message"`
	FinishReason string          `json:"finish_reason,omitempty"`
}

type stubMessageWire struct {
	Role      string     `json:"role"`
	Content   string     `json:"content"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}

// stubInferenceServer is a deterministic OpenAI/Ollama-compatible inference
// server. It serves /v1/chat/completions and replays queued responses in order;
// once exhausted it repeats the final scripted response. Requests are captured
// for assertions.
type stubInferenceServer struct {
	server    *httptest.Server
	mu        sync.Mutex
	responses []stubResponse
	idx       int
	requests  []chatRequest
	// streamFinal makes the stub speak SSE for a tools-disabled stream too
	// (the handoff turn after the tool loop ends), as a real endpoint does.
	streamFinal bool
}

// newStubInferenceServer starts a stub server with the given scripted responses
// and registers cleanup on the test.
func newStubInferenceServer(t *testing.T, responses ...stubResponse) *stubInferenceServer {
	t.Helper()
	s := &stubInferenceServer{responses: responses}
	s.server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.server.Close)
	return s
}

// URL is the base inference URL to pass to the agent inference functions.
func (s *stubInferenceServer) URL() string { return s.server.URL }

// callCount returns how many inference requests the stub has served.
func (s *stubInferenceServer) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// requestAt returns one captured chat request by index.
func (s *stubInferenceServer) requestAt(i int) chatRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[i]
}

// lastRequest returns the most recently received chat request (for assertions).
func (s *stubInferenceServer) lastRequest() (chatRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		return chatRequest{}, false
	}
	return s.requests[len(s.requests)-1], true
}

func (s *stubInferenceServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/chat/completions" {
		http.Error(w, "stub: unsupported path "+r.URL.Path, http.StatusNotFound)
		return
	}

	var req chatRequest
	_ = json.NewDecoder(r.Body).Decode(&req)

	s.mu.Lock()
	s.requests = append(s.requests, req)
	var resp stubResponse
	switch {
	case s.idx < len(s.responses):
		resp = s.responses[s.idx]
		s.idx++
	case len(s.responses) > 0:
		resp = s.responses[len(s.responses)-1]
	}
	s.mu.Unlock()

	status := resp.status
	if status == 0 {
		status = http.StatusOK
	}
	if status != http.StatusOK {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp.errorBody))
		return
	}
	// SSE only for a streaming tool round (stream + tools). The tools-disabled
	// final turn stays a JSON body, which the stream reader ignores, so the
	// loop's empty-stream fallback is unchanged.
	if req.Stream && (len(req.Tools) > 0 || s.streamFinal) {
		writeStubSSE(w, resp)
		return
	}

	wire := stubChatWire{Usage: resp.usage}
	if !resp.noChoices {
		wire.Choices = []stubChoiceWire{{
			Message: stubMessageWire{
				Role:      "assistant",
				Content:   resp.content,
				ToolCalls: resp.toolCalls,
			},
			FinishReason: resp.finishReason,
		}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(wire)
}

// writeStubSSE speaks one scripted reply as OpenAI stream chunks. Content is
// one delta so a test that expects a single text_delta still sees one. Tool
// calls are one fragment each; arguments are complete in that fragment.
func writeStubSSE(w http.ResponseWriter, resp stubResponse) {
	w.Header().Set("Content-Type", "text/event-stream")
	write := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	if !resp.noChoices {
		if resp.content != "" {
			write(map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{"content": resp.content}}},
			})
		}
		for i, tc := range resp.toolCalls {
			write(map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{
					"tool_calls": []any{map[string]any{
						"index": i,
						"id":    tc.ID,
						"type":  tc.Type,
						"function": map[string]any{
							"name":      tc.Function.Name,
							"arguments": tc.Function.Arguments,
						},
					}},
				}}},
			})
		}
	}
	tail := map[string]any{"delta": map[string]any{}}
	if resp.finishReason != "" {
		tail["finish_reason"] = resp.finishReason
	}
	chunk := map[string]any{"choices": []any{tail}}
	if resp.usage != nil {
		chunk["usage"] = resp.usage
	}
	if resp.finishReason != "" || resp.usage != nil {
		write(chunk)
	}
	fmt.Fprintf(w, "data: [DONE]\n\n")
}
