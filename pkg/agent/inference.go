package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	thinkTagRE        = regexp.MustCompile(`(?s)<think>.*?</think>`)
	orphanThinkRe     = regexp.MustCompile(`</?think>`)
	xmlToolCallRe     = regexp.MustCompile(`(?s)<minimax:tool_call>\s*<invoke\s*name="([^"]+)">(.*?)</invoke>\s*</minimax:tool_call>`)
	xmlParamRe        = regexp.MustCompile(`<parameter name="([^"]+)">([^<]*)</parameter>`)
	minimaxToolCallRE = regexp.MustCompile(`(?s)<minimax:tool_call>(.*?)</minimax:tool_call>`)
	// Hermes/Qwen function-call format: <tool_call><function=NAME><parameter=KEY>VALUE</parameter>…</function></tool_call>.
	// Qwen models (qwen27b-worker, qwen-reserved) emit this; without a parser it leaks
	// as raw text into the reply (observed live in the cockpit 2026-07-26).
	qwenToolCallRE  = regexp.MustCompile(`(?s)<tool_call>(.*?)</tool_call>`)
	qwenFunctionRE  = regexp.MustCompile(`<function=([^>\s]+)\s*>`)
	qwenParameterRE = regexp.MustCompile(`(?s)<parameter=([^>\s]+)\s*>(.*?)</parameter>`)
)

func stripThinkTags(s string) string {
	s = thinkTagRE.ReplaceAllString(s, "")
	s = orphanThinkRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func parseMiniMaxToolCalls(content string) ([]ToolCall, string) {
	matches := minimaxToolCallRE.FindAllStringSubmatch(content, -1)
	if len(matches) == 0 {
		return nil, content
	}
	invokeRE := regexp.MustCompile(`(?s)<invoke\s*name="([^"]+)">`)
	paramRE := regexp.MustCompile(`(?s)<parameter\s+name="([^"]+)">(.*?)</parameter>`)
	calls := make([]ToolCall, 0, len(matches))
	for i, m := range matches {
		block := m[1]
		invoke := invokeRE.FindStringSubmatch(block)
		if len(invoke) < 2 {
			continue
		}
		name := strings.TrimSpace(invoke[1])
		if name == "" {
			continue
		}
		args := map[string]string{}
		for _, pm := range paramRE.FindAllStringSubmatch(block, -1) {
			if len(pm) < 3 {
				continue
			}
			k := strings.TrimSpace(pm[1])
			if k == "" {
				continue
			}
			args[k] = strings.TrimSpace(pm[2])
		}
		b, err := json.Marshal(args)
		if err != nil {
			continue
		}
		calls = append(calls, ToolCall{
			ID:   fmt.Sprintf("mm_%d", i),
			Type: "function",
			Function: ToolCallFunction{
				Name:      name,
				Arguments: string(b),
			},
		})
	}
	if len(calls) == 0 {
		return nil, content
	}
	cleaned := minimaxToolCallRE.ReplaceAllString(content, "")
	return calls, cleaned
}

// parseQwenToolCalls extracts Hermes/Qwen-format tool calls (<tool_call><function=
// NAME><parameter=KEY>VALUE</parameter>…</function></tool_call>) that the OpenAI
// tool_calls field did not carry. Without this the raw XML leaks into the reply —
// the interlocutor looked broken in the cockpit until this landed.
func parseQwenToolCalls(content string) ([]ToolCall, string) {
	blocks := qwenToolCallRE.FindAllStringSubmatch(content, -1)
	if len(blocks) == 0 {
		return nil, content
	}
	calls := make([]ToolCall, 0, len(blocks))
	for i, m := range blocks {
		block := m[1]
		fn := qwenFunctionRE.FindStringSubmatch(block)
		if len(fn) < 2 {
			continue
		}
		name := strings.TrimSpace(fn[1])
		if name == "" {
			continue
		}
		args := map[string]string{}
		for _, pm := range qwenParameterRE.FindAllStringSubmatch(block, -1) {
			if len(pm) < 3 {
				continue
			}
			k := strings.TrimSpace(pm[1])
			if k == "" {
				continue
			}
			args[k] = strings.TrimSpace(pm[2])
		}
		b, err := json.Marshal(args)
		if err != nil {
			continue
		}
		calls = append(calls, ToolCall{
			ID:       fmt.Sprintf("qw_%d", i),
			Type:     "function",
			Function: ToolCallFunction{Name: name, Arguments: string(b)},
		})
	}
	if len(calls) == 0 {
		return nil, content
	}
	return calls, qwenToolCallRE.ReplaceAllString(content, "")
}

// hasFinalToolCallXML reports whether content carries a minimax OR Hermes/Qwen
// tool-call block — the guard for the final-content handler, kept as a helper so
// callers stay single-condition.
func hasFinalToolCallXML(content string) bool {
	return strings.Contains(content, "<minimax:tool_call>") || strings.Contains(content, "<tool_call>")
}

// extractAndExecuteXMLToolCalls executes any XML tool calls in content — both the
// minimax (<minimax:tool_call><invoke>) and Hermes/Qwen (<tool_call><function=…>)
// formats — and returns the content with EVERY such block stripped, so raw
// tool-call XML can never leak to the operator, even a block that would not parse
// into a call (the #149 leak). A malformed match is skipped, not fatal.
func extractAndExecuteXMLToolCalls(content string, execute func(ToolCall) ToolResult) (cleanedContent string, toolResults []ToolResult) {
	var calls []ToolCall
	for i, m := range xmlToolCallRe.FindAllStringSubmatch(content, -1) {
		if len(m) < 3 {
			continue
		}
		toolName := strings.TrimSpace(m[1])
		if toolName == "" {
			continue
		}
		args := map[string]string{}
		for _, pm := range xmlParamRe.FindAllStringSubmatch(m[2], -1) {
			if len(pm) >= 3 {
				if key := strings.TrimSpace(pm[1]); key != "" {
					args[key] = strings.TrimSpace(pm[2])
				}
			}
		}
		argBytes, err := json.Marshal(args)
		if err != nil {
			continue
		}
		calls = append(calls, ToolCall{
			ID:       fmt.Sprintf("xml_%d", i),
			Type:     "function",
			Function: ToolCallFunction{Name: toolName, Arguments: string(argBytes)},
		})
	}
	qwCalls, _ := parseQwenToolCalls(content)
	calls = append(calls, qwCalls...)
	cleaned := strings.TrimSpace(qwenToolCallRE.ReplaceAllString(xmlToolCallRe.ReplaceAllString(content, ""), ""))
	if len(calls) == 0 {
		if cleaned == strings.TrimSpace(content) {
			return content, nil
		}
		return cleaned, nil
	}
	results := make([]ToolResult, 0, len(calls))
	for _, tc := range calls {
		results = append(results, execute(tc))
	}
	return cleaned, results
}

// UnmarshalJSON accepts arguments as a JSON string (the OpenAI wire
// shape) or as an object (some local servers emit the args already
// parsed). An object is re-encoded so the tool registry still receives
// a string.
func (f *ToolCallFunction) UnmarshalJSON(data []byte) error {
	var raw struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	f.Name = raw.Name
	args := bytes.TrimSpace(raw.Arguments)
	if len(args) == 0 || string(args) == "null" {
		f.Arguments = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(args, &s); err == nil {
		f.Arguments = s
		return nil
	}
	f.Arguments = string(args)
	return nil
}

// UnmarshalJSON accepts content as a string, JSON null, or an array of
// {type,text} parts. A tool-call turn from LiteLLM carries content: null;
// rejecting that dropped the whole choice.
func (m *chatMessage) UnmarshalJSON(data []byte) error {
	var raw struct {
		Role      string          `json:"role"`
		Content   json.RawMessage `json:"content"`
		ToolCalls []ToolCall      `json:"tool_calls"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	content, err := chatContentFromRaw(raw.Content)
	if err != nil {
		return err
	}
	m.Role = raw.Role
	m.Content = content
	m.ToolCalls = raw.ToolCalls
	return nil
}

func chatContentFromRaw(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(trimmed, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "" || p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String(), nil
	}
	return "", fmt.Errorf("content is not a string, null, or text parts")
}

// UnmarshalJSON reads "message" (OpenAI, LiteLLM) and falls back to
// "Message" (the capital key the in-repo stubs emit).
func (c *chatChoice) UnmarshalJSON(data []byte) error {
	var raw struct {
		Message      json.RawMessage `json:"message"`
		MessageUp    json.RawMessage `json:"Message"`
		FinishReason *string         `json:"finish_reason"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.FinishReason != nil {
		c.FinishReason = *raw.FinishReason
	}
	body := raw.Message
	if len(bytes.TrimSpace(body)) == 0 || string(bytes.TrimSpace(body)) == "null" {
		body = raw.MessageUp
	}
	if len(bytes.TrimSpace(body)) == 0 || string(bytes.TrimSpace(body)) == "null" {
		return nil
	}
	return json.Unmarshal(body, &c.Message)
}

func useResponsesAPI(model string) bool {
	return strings.Contains(strings.ToLower(model), "codex")
}

// useAnthropicAPI returns true for model names containing "claude".
func useAnthropicAPI(model string) bool {
	return strings.Contains(strings.ToLower(model), "claude")
}

// maxInferenceConnRetries bounds how many times a failed inference connection is
// retried. The local model fabric is a set of per-host llama-servers (O-149); a
// contended or bounced server closes the socket (EOF/reset) and, without this, a
// single drop kills the whole turn — which reads as a total outage to the operator.
const maxInferenceConnRetries = 3

// inferenceRetryBaseDelay is the first backoff step (doubled each retry). A var so
// tests can shrink it.
var inferenceRetryBaseDelay = 400 * time.Millisecond

// doInferenceRequest issues an inference HTTP request, retrying transient
// connection failures with bounded exponential backoff. A non-nil error from Do
// means NO response was received (the socket dropped before headers), so a retry
// has no duplicate side effect — this never retries a request the server actually
// began answering. build() is called per attempt because the request body is
// consumed on each try. Every retry is logged: doctrine is escalate loudly,
// degrade never silently — a silent retry would hide fabric flakiness.
func doInferenceRequest(ctx context.Context, build func() (*http.Request, error)) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt <= maxInferenceConnRetries; attempt++ {
		if attempt > 0 {
			LogJSON("warn", "inference connection failed, retrying", map[string]interface{}{
				"event":   "inference_retry",
				"attempt": attempt,
				"max":     maxInferenceConnRetries,
				"error":   lastErr.Error(),
			})
			noteDegrade(ctx, "inference_retry", map[string]interface{}{
				"attempt": attempt,
				"max":     maxInferenceConnRetries,
				"error":   lastErr.Error(),
			})
			select {
			case <-time.After(inferenceRetryBaseDelay * time.Duration(int64(1)<<(attempt-1))):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		req, err := build()
		if err != nil {
			return nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("after %d attempts: %w", maxInferenceConnRetries+1, lastErr)
}

func callOllamaNonStreamingWithContext(ctx context.Context, messages []Message, defs []ToolDef, inferenceURL, model, apiKey, reasoningEffort string, maxTokens int) (chatResponse, error) {
	if useAnthropicAPI(model) {
		return callAnthropicNonStreamingWithContext(ctx, messages, defs, inferenceURL, model, apiKey)
	}
	if useResponsesAPI(model) {
		return callResponsesNonStreamingWithContext(ctx, messages, defs, inferenceURL, model, apiKey)
	}
	return callChatCompletionsNonStreamingWithContext(ctx, messages, defs, inferenceURL, model, apiKey, reasoningEffort, maxTokens)
}

func chatCompletionsEndpoint(inferenceURL string) string {
	base := strings.TrimRight(strings.TrimSpace(inferenceURL), "/")
	if strings.HasSuffix(base, "/v1") || strings.HasSuffix(base, "/v1beta/openai") {
		return base + "/chat/completions"
	}
	return base + "/v1/chat/completions"
}

func callChatCompletionsNonStreamingWithContext(ctx context.Context, messages []Message, defs []ToolDef, inferenceURL, model, apiKey, reasoningEffort string, maxTokens int) (chatResponse, error) {
	endpoint := chatCompletionsEndpoint(inferenceURL)
	req := chatRequest{Model: model, Messages: messages, Stream: false, Tools: defs, MaxTokens: maxTokens}
	if reasoningEffort != "" {
		req.ReasoningEffort = &reasoningEffort
	}
	body, err := json.Marshal(req)
	if err != nil {
		return chatResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}
	resp, err := doInferenceRequest(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		return req, nil
	})
	if err != nil {
		return chatResponse{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return chatResponse{}, fmt.Errorf("inference returned %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return chatResponse{}, fmt.Errorf("failed to parse response: %w", err)
	}
	if len(out.Choices) > 0 {
		out.Choices[0].Message.Content = stripThinkTags(out.Choices[0].Message.Content)
		out.FinishReason = out.Choices[0].FinishReason
	}
	return out, nil
}

func callResponsesNonStreamingWithContext(ctx context.Context, messages []Message, defs []ToolDef, inferenceURL, model, apiKey string) (chatResponse, error) {
	endpoint := strings.TrimRight(inferenceURL, "/") + "/v1/responses"
	body, err := json.Marshal(responsesRequest{Model: model, Input: convertMessagesForResponses(messages), Stream: false, Tools: convertToolDefsForResponses(defs)})
	if err != nil {
		return chatResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}
	resp, err := doInferenceRequest(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		return req, nil
	})
	if err != nil {
		return chatResponse{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return chatResponse{}, fmt.Errorf("inference returned %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out responsesResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return chatResponse{}, fmt.Errorf("failed to parse response: %w", err)
	}
	var normalized chatResponse
	normalized.Choices = append(normalized.Choices, chatChoice{Message: chatMessage{Role: "assistant"}})
	msg := &normalized.Choices[0].Message
	var content strings.Builder
	for i, item := range out.Output {
		switch item.Type {
		case "Message":
			for _, part := range item.Content {
				if part.Type == "output_text" {
					content.WriteString(part.Text)
				}
			}
		case "function_call":
			callID := strings.TrimSpace(item.CallID)
			if callID == "" {
				callID = strings.TrimSpace(item.ID)
			}
			if callID == "" {
				callID = fmt.Sprintf("responses_%d", i)
			}
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID:   callID,
				Type: "function",
				Function: ToolCallFunction{
					Name:      strings.TrimSpace(item.Name),
					Arguments: strings.TrimSpace(item.Arguments),
				},
			})
		}
	}
	msg.Content = stripThinkTags(content.String())
	return normalized, nil
}

func callAnthropicNonStreamingWithContext(ctx context.Context, messages []Message, defs []ToolDef, inferenceURL, model, apiKey string) (chatResponse, error) {
	endpoint := strings.TrimRight(inferenceURL, "/") + "/v1/messages"
	systemPrompt, anthropicMsgs := convertMessagesForAnthropic(messages)
	reqBody := anthropicRequest{
		Model:     model,
		MaxTokens: 16384,
		System:    systemPrompt,
		Messages:  anthropicMsgs,
		Stream:    false,
		Tools:     convertToolDefsForAnthropic(defs),
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return chatResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}
	resp, err := doInferenceRequest(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
		return req, nil
	})
	if err != nil {
		return chatResponse{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return chatResponse{}, fmt.Errorf("inference returned %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out anthropicResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return chatResponse{}, fmt.Errorf("failed to parse response: %w", err)
	}
	var normalized chatResponse
	normalized.Choices = append(normalized.Choices, chatChoice{Message: chatMessage{Role: "assistant"}})
	msg := &normalized.Choices[0].Message
	var contentBuf strings.Builder
	for i, block := range out.Content {
		switch block.Type {
		case "text":
			contentBuf.WriteString(block.Text)
		case "tool_use":
			argStr := "{}"
			if len(block.Input) > 0 {
				argStr = string(block.Input)
			}
			callID := strings.TrimSpace(block.ID)
			if callID == "" {
				callID = fmt.Sprintf("anthropic_%d", i)
			}
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID:   callID,
				Type: "function",
				Function: ToolCallFunction{
					Name:      block.Name,
					Arguments: argStr,
				},
			})
		}
	}
	msg.Content = stripThinkTags(contentBuf.String())
	return normalized, nil
}

func streamOllamaWithContext(ctx context.Context, messages []Message, defs []ToolDef, inferenceURL, model, apiKey, reasoningEffort string, maxTokens int) <-chan inferenceStreamEvent {
	if useAnthropicAPI(model) {
		return streamAnthropicWithContext(ctx, messages, defs, inferenceURL, model, apiKey)
	}
	if useResponsesAPI(model) {
		return streamResponsesWithContext(ctx, messages, defs, inferenceURL, model, apiKey)
	}
	return streamChatCompletionsWithContext(ctx, messages, defs, inferenceURL, model, apiKey, reasoningEffort, maxTokens)
}

const (
	repetitionBufferSize    = 500
	repetitionCheckInterval = 50
	repetitionWindowSize    = 100
	repetitionThreshold     = 3
)

// repetitionDetector flags streaming output that is stuck in a loop by looking
// for the same window of trailing bytes repeating multiple times across an
// assembled rolling buffer. It works on assembled text instead of per-chunk
// equality, so the detection survives the inference server splitting a
// repeated token across arbitrary chunk boundaries.
var errStreamCanceled = fmt.Errorf("stream canceled")

func streamChatCompletionsWithContext(ctx context.Context, messages []Message, defs []ToolDef, inferenceURL, model, apiKey, reasoningEffort string, maxTokens int) <-chan inferenceStreamEvent {
	chunks := make(chan inferenceStreamEvent)
	go func() {
		defer close(chunks)
		send := func(evt inferenceStreamEvent) bool {
			select {
			case chunks <- evt:
				return true
			case <-ctx.Done():
				return false
			}
		}
		endpoint := chatCompletionsEndpoint(inferenceURL)
		// include_usage asks the server to put token accounting in a final
		// chunk; servers that ignore it simply omit usage, so this is safe.
		req := chatRequest{Model: model, Messages: messages, Stream: true, Tools: defs, MaxTokens: maxTokens, StreamOptions: &chatStreamOptions{IncludeUsage: true}}
		if reasoningEffort != "" {
			req.ReasoningEffort = &reasoningEffort
		}
		body, err := json.Marshal(req)
		if err != nil {
			send(inferenceStreamEvent{Err: fmt.Errorf("failed to marshal request: %w", err)})
			return
		}
		resp, err := doInferenceRequest(ctx, func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			if apiKey != "" {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			}
			return req, nil
		})
		if err != nil {
			send(inferenceStreamEvent{Err: fmt.Errorf("request failed: %w", err)})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			send(inferenceStreamEvent{Err: fmt.Errorf("inference returned %s: %s", resp.Status, strings.TrimSpace(string(b)))})
			return
		}
		reader := bufio.NewReader(resp.Body)
		detector := newRepetitionDetector()
		var streamUsage *UsageInfo
		var finishReason string
		var acc []accumulatedToolCall
		flushTools := func() bool {
			calls := finishAccumulatedToolCalls(acc)
			acc = nil
			if len(calls) == 0 {
				return true
			}
			return send(inferenceStreamEvent{ToolCalls: calls})
		}
		for {
			line, err := reader.ReadString('\n')
			if err == io.EOF {
				break
			}
			if err != nil {
				send(inferenceStreamEvent{Err: fmt.Errorf("failed reading stream: %w", err)})
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := line[6:]
			if payload == "[DONE]" {
				break
			}
			var chunk streamChunk
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				send(inferenceStreamEvent{Err: fmt.Errorf("failed to parse chunk: %w", err)})
				return
			}
			if chunk.Usage != nil {
				streamUsage = chunk.Usage
			}
			if len(chunk.Choices) == 0 {
				continue
			}
			if fr := chunk.Choices[0].FinishReason; fr != nil && *fr != "" {
				finishReason = *fr
			}
			delta := chunk.Choices[0].Delta
			if len(delta.ToolCalls) > 0 {
				acc = appendToolCallDeltas(acc, delta.ToolCalls)
			}
			if delta.Content != "" {
				content := delta.Content
				if detector.observe(content) {
					LogJSON("warn", "repetition loop detected", map[string]interface{}{"event": "repetition_detected", "action": "truncating_response"})
					flushTools()
					return
				}
				if !send(inferenceStreamEvent{Content: content}) {
					return
				}
			}
		}
		if !flushTools() {
			return
		}
		if streamUsage != nil || finishReason != "" {
			send(inferenceStreamEvent{Usage: streamUsage, FinishReason: finishReason})
		}
	}()
	return chunks
}

// accumulatedToolCall concatenates one streamed tool call by index.
type accumulatedToolCall struct {
	id, typ, name string
	args          strings.Builder
}

// appendToolCallDeltas folds OpenAI tool-call fragments into acc. An index
// past 64 is dropped: a completion does not legitimately emit that many
// calls, and a huge index must not allocate without bound.
func appendToolCallDeltas(acc []accumulatedToolCall, deltas []streamToolCallDelta) []accumulatedToolCall {
	for _, d := range deltas {
		if d.Index < 0 || d.Index > 64 {
			continue
		}
		for len(acc) <= d.Index {
			acc = append(acc, accumulatedToolCall{})
		}
		c := &acc[d.Index]
		if d.ID != "" {
			c.id = d.ID
		}
		if d.Type != "" {
			c.typ = d.Type
		}
		if d.Function.Name != "" {
			c.name = d.Function.Name
		}
		c.args.WriteString(d.Function.Arguments)
	}
	return acc
}

func finishAccumulatedToolCalls(acc []accumulatedToolCall) []ToolCall {
	if len(acc) == 0 {
		return nil
	}
	out := make([]ToolCall, 0, len(acc))
	for i := range acc {
		c := &acc[i]
		if strings.TrimSpace(c.name) == "" {
			continue
		}
		args := c.args.String()
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		typ := c.typ
		if typ == "" {
			typ = "function"
		}
		out = append(out, ToolCall{
			ID:   c.id,
			Type: typ,
			Function: ToolCallFunction{
				Name:      c.name,
				Arguments: args,
			},
		})
	}
	return out
}

// thinkFilter drops <think> spans that may split across stream chunks.
type thinkFilter struct {
	inside bool
}

func (f *thinkFilter) push(chunk string) string {
	combined := chunk
	cleaned := ""
	if f.inside {
		if idx := strings.Index(combined, "</think>"); idx >= 0 {
			f.inside = false
			combined = combined[idx+len("</think>"):]
		} else {
			return ""
		}
	}
	if idx := strings.Index(combined, "<think>"); idx >= 0 {
		cleaned = combined[:idx]
		f.inside = true
		if end := strings.Index(combined[idx:], "</think>"); end >= 0 {
			f.inside = false
			cleaned += combined[idx+end+len("</think>"):]
		}
	} else {
		cleaned = combined
	}
	return orphanThinkRe.ReplaceAllString(cleaned, "")
}

// callToolRound is the tool loop's inference call. StreamToolRounds uses the
// streaming endpoint and emits visible text as it arrives; otherwise the
// call stays the non-streaming completion the k8s shell has always used.
func callToolRound(ctx context.Context, deps Deps, messages []Message, emit func(interface{}) bool) (chatResponse, error) {
	if !deps.StreamToolRounds {
		return callOllamaNonStreamingWithContext(ctx, messages, deps.ToolDefs, deps.InferenceURL, deps.Model, deps.APIKey, deps.ReasoningEffort, deps.MaxCompletionTokens)
	}
	return streamToolRound(ctx, messages, deps.ToolDefs, deps.InferenceURL, deps.Model, deps.APIKey, deps.ReasoningEffort, deps.MaxCompletionTokens, func(delta string) bool {
		return emit(SSEChunk{Type: "content", Content: delta, Done: false})
	})
}

// streamToolRound streams one chat completion, emits think-stripped content
// deltas through onDelta, and returns the assembled assistant message (full
// content plus tool calls). onDelta may be nil. A false onDelta cancels the
// stream and returns context.Canceled.
func streamToolRound(ctx context.Context, messages []Message, defs []ToolDef, inferenceURL, model, apiKey, reasoningEffort string, maxTokens int, onDelta func(string) bool) (chatResponse, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var content strings.Builder
	var calls []ToolCall
	var usage *UsageInfo
	var finishReason string
	var think thinkFilter
	for evt := range streamOllamaWithContext(streamCtx, messages, defs, inferenceURL, model, apiKey, reasoningEffort, maxTokens) {
		if evt.Err != nil {
			return chatResponse{}, evt.Err
		}
		if evt.Usage != nil {
			usage = evt.Usage
		}
		if evt.FinishReason != "" {
			finishReason = evt.FinishReason
		}
		if len(evt.ToolCalls) > 0 {
			calls = append(calls, evt.ToolCalls...)
		}
		if evt.Content == "" {
			continue
		}
		content.WriteString(evt.Content)
		visible := think.push(evt.Content)
		if visible == "" || onDelta == nil {
			continue
		}
		if !onDelta(visible) {
			cancel()
			return chatResponse{}, context.Canceled
		}
	}
	if err := streamCtx.Err(); err != nil && ctx.Err() != nil {
		return chatResponse{}, err
	}
	msg := chatMessage{Role: "assistant", Content: content.String(), ToolCalls: calls}
	resp := chatResponse{Usage: usage, FinishReason: finishReason}
	if content.Len() > 0 || len(calls) > 0 {
		resp.Choices = []chatChoice{{Message: msg}}
	}
	return resp, nil
}

func streamResponsesWithContext(ctx context.Context, messages []Message, defs []ToolDef, inferenceURL, model, apiKey string) <-chan inferenceStreamEvent {
	chunks := make(chan inferenceStreamEvent)
	go func() {
		defer close(chunks)
		send := func(evt inferenceStreamEvent) bool {
			select {
			case chunks <- evt:
				return true
			case <-ctx.Done():
				return false
			}
		}
		endpoint := strings.TrimRight(inferenceURL, "/") + "/v1/responses"
		body, err := json.Marshal(responsesRequest{Model: model, Input: convertMessagesForResponses(messages), Stream: true, Tools: convertToolDefsForResponses(defs)})
		if err != nil {
			send(inferenceStreamEvent{Err: fmt.Errorf("failed to marshal request: %w", err)})
			return
		}
		resp, err := doInferenceRequest(ctx, func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			if apiKey != "" {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			}
			return req, nil
		})
		if err != nil {
			send(inferenceStreamEvent{Err: fmt.Errorf("request failed: %w", err)})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			send(inferenceStreamEvent{Err: fmt.Errorf("inference returned %s: %s", resp.Status, strings.TrimSpace(string(b)))})
			return
		}
		type pendingCall struct {
			id   string
			name string
			args strings.Builder
		}
		pending := map[string]*pendingCall{}
		finalizePending := func() {
			keys := make([]string, 0, len(pending))
			for k := range pending {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p := pending[k]
				if strings.TrimSpace(p.name) == "" {
					continue
				}
				argText := strings.TrimSpace(p.args.String())
				if argText == "" {
					argText = "{}"
				}
				if !send(inferenceStreamEvent{ToolCalls: []ToolCall{{
					ID:   p.id,
					Type: "function",
					Function: ToolCallFunction{
						Name:      p.name,
						Arguments: argText,
					},
				}}}) {
					return
				}
			}
			clear(pending)
		}
		reader := bufio.NewReader(resp.Body)
		var eventName string
		var dataLines []string
		flush := func() error {
			if eventName == "" && len(dataLines) == 0 {
				return nil
			}
			data := strings.Join(dataLines, "\n")
			switch eventName {
			case "response.output_text.delta":
				var payload struct {
					Delta string `json:"delta"`
				}
				if err := json.Unmarshal([]byte(data), &payload); err != nil {
					return err
				}
				if payload.Delta != "" {
					if !send(inferenceStreamEvent{Content: payload.Delta}) {
						return errStreamCanceled
					}
				}
			case "response.output_item.added", "response.output_item.done":
				var payload struct {
					Item responsesOutputItem `json:"item"`
				}
				if err := json.Unmarshal([]byte(data), &payload); err == nil {
					if payload.Item.Type == "function_call" {
						key := strings.TrimSpace(payload.Item.CallID)
						if key == "" {
							key = strings.TrimSpace(payload.Item.ID)
						}
						if key == "" {
							key = payload.Item.Name
						}
						pc := pending[key]
						if pc == nil {
							pc = &pendingCall{id: key}
							pending[key] = pc
						}
						if strings.TrimSpace(payload.Item.CallID) != "" {
							pc.id = strings.TrimSpace(payload.Item.CallID)
						}
						if strings.TrimSpace(payload.Item.Name) != "" {
							pc.name = strings.TrimSpace(payload.Item.Name)
						}
						if strings.TrimSpace(payload.Item.Arguments) != "" {
							pc.args.Reset()
							pc.args.WriteString(strings.TrimSpace(payload.Item.Arguments))
						}
					}
				}
			case "response.function_call_arguments.delta":
				var payload struct {
					Delta  string `json:"delta"`
					ItemID string `json:"item_id"`
					CallID string `json:"call_id"`
					Name   string `json:"name"`
				}
				if err := json.Unmarshal([]byte(data), &payload); err != nil {
					return err
				}
				key := strings.TrimSpace(payload.CallID)
				if key == "" {
					key = strings.TrimSpace(payload.ItemID)
				}
				if key == "" {
					key = strings.TrimSpace(payload.Name)
				}
				if key == "" {
					key = fmt.Sprintf("responses_%d", len(pending))
				}
				pc := pending[key]
				if pc == nil {
					pc = &pendingCall{id: key}
					pending[key] = pc
				}
				if strings.TrimSpace(payload.CallID) != "" {
					pc.id = strings.TrimSpace(payload.CallID)
				}
				if strings.TrimSpace(payload.Name) != "" {
					pc.name = strings.TrimSpace(payload.Name)
				}
				pc.args.WriteString(payload.Delta)
			case "response.function_call_arguments.done":
				finalizePending()
			case "response.completed":
				finalizePending()
			}
			eventName = ""
			dataLines = nil
			return nil
		}
		for {
			line, err := reader.ReadString('\n')
			if err == io.EOF {
				_ = flush()
				break
			}
			if err != nil {
				send(inferenceStreamEvent{Err: fmt.Errorf("failed reading stream: %w", err)})
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if err := flush(); err != nil {
					if err == errStreamCanceled {
						return
					}
					send(inferenceStreamEvent{Err: fmt.Errorf("failed to parse chunk: %w", err)})
					return
				}
				continue
			}
			if strings.HasPrefix(line, "event:") {
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
				continue
			}
			if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
	}()
	return chunks
}

func streamAnthropicWithContext(ctx context.Context, messages []Message, defs []ToolDef, inferenceURL, model, apiKey string) <-chan inferenceStreamEvent {
	chunks := make(chan inferenceStreamEvent)
	go func() {
		defer close(chunks)
		send := func(evt inferenceStreamEvent) bool {
			select {
			case chunks <- evt:
				return true
			case <-ctx.Done():
				return false
			}
		}
		endpoint := strings.TrimRight(inferenceURL, "/") + "/v1/messages"
		systemPrompt, anthropicMsgs := convertMessagesForAnthropic(messages)
		reqBody := anthropicRequest{
			Model:     model,
			MaxTokens: 16384,
			System:    systemPrompt,
			Messages:  anthropicMsgs,
			Stream:    true,
			Tools:     convertToolDefsForAnthropic(defs),
		}
		body, err := json.Marshal(reqBody)
		if err != nil {
			send(inferenceStreamEvent{Err: fmt.Errorf("failed to marshal request: %w", err)})
			return
		}
		resp, err := doInferenceRequest(ctx, func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", apiKey)
			req.Header.Set("anthropic-version", "2023-06-01")
			return req, nil
		})
		if err != nil {
			send(inferenceStreamEvent{Err: fmt.Errorf("request failed: %w", err)})
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			send(inferenceStreamEvent{Err: fmt.Errorf("inference returned %s: %s", resp.Status, strings.TrimSpace(string(b)))})
			return
		}

		type pendingToolCall struct {
			id   string
			name string
			args strings.Builder
		}
		pendingByIndex := map[int]*pendingToolCall{}
		finalize := func(index int) bool {
			pc := pendingByIndex[index]
			if pc == nil {
				return true
			}
			argText := strings.TrimSpace(pc.args.String())
			if argText == "" {
				argText = "{}"
			}
			if !send(inferenceStreamEvent{ToolCalls: []ToolCall{{
				ID:   pc.id,
				Type: "function",
				Function: ToolCallFunction{
					Name:      pc.name,
					Arguments: argText,
				},
			}}}) {
				return false
			}
			delete(pendingByIndex, index)
			return true
		}

		reader := bufio.NewReader(resp.Body)
		var eventName string
		var dataLines []string
		flush := func() error {
			if eventName == "" && len(dataLines) == 0 {
				return nil
			}
			data := strings.Join(dataLines, "\n")
			var evt anthropicStreamEvent
			if err := json.Unmarshal([]byte(data), &evt); err != nil {
				eventName = ""
				dataLines = nil
				return nil
			}

			switch eventName {
			case "content_block_start":
				if evt.ContentBlock != nil && evt.ContentBlock.Type == "tool_use" {
					pc := &pendingToolCall{
						id:   strings.TrimSpace(evt.ContentBlock.ID),
						name: strings.TrimSpace(evt.ContentBlock.Name),
					}
					if len(evt.ContentBlock.Input) > 0 {
						pc.args.Write(evt.ContentBlock.Input)
					}
					pendingByIndex[evt.Index] = pc
				}
			case "content_block_delta":
				if evt.Delta != nil {
					if evt.Delta.Type == "text_delta" && evt.Delta.Text != "" {
						if !send(inferenceStreamEvent{Content: evt.Delta.Text}) {
							return errStreamCanceled
						}
					} else if evt.Delta.Type == "input_json_delta" && evt.Delta.PartialJSON != "" {
						if pc := pendingByIndex[evt.Index]; pc != nil {
							pc.args.WriteString(evt.Delta.PartialJSON)
						}
					}
				}
			case "content_block_stop":
				if !finalize(evt.Index) {
					return errStreamCanceled
				}
			case "message_stop":
				indexes := make([]int, 0, len(pendingByIndex))
				for idx := range pendingByIndex {
					indexes = append(indexes, idx)
				}
				sort.Ints(indexes)
				for _, idx := range indexes {
					if !finalize(idx) {
						return errStreamCanceled
					}
				}
			}
			eventName = ""
			dataLines = nil
			return nil
		}

		for {
			line, err := reader.ReadString('\n')
			if err == io.EOF {
				_ = flush()
				break
			}
			if err != nil {
				send(inferenceStreamEvent{Err: fmt.Errorf("failed reading stream: %w", err)})
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if err := flush(); err != nil {
					if err == errStreamCanceled {
						return
					}
					send(inferenceStreamEvent{Err: fmt.Errorf("failed to parse chunk: %w", err)})
					return
				}
				continue
			}
			if strings.HasPrefix(line, "event:") {
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
				continue
			}
			if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
	}()
	return chunks
}
