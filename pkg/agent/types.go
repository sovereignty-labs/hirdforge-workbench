package agent

import (
	"encoding/json"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

type (
	ToolResult       = toolpkg.ToolResult
	ToolCallFunction struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	ToolCall struct {
		ID       string           `json:"id"`
		Type     string           `json:"type"`
		Function ToolCallFunction `json:"function"`
	}
	Message struct {
		Role       string     `json:"role"`
		Content    string     `json:"content"`
		ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
		ToolCallID string     `json:"tool_call_id,omitempty"`
	}
	ToolProperty struct {
		Type        string `json:"type"`
		Description string `json:"description"`
		// Items is the element schema of an "array" parameter (OpenAI/llama.cpp
		// require "items" on arrays). Nil omits the field.
		Items *ToolProperty `json:"items,omitempty"`
		// Properties are the member schemas of an "object" parameter.
		Properties map[string]ToolProperty `json:"properties,omitempty"`
		// Required lists required member keys of an "object" parameter.
		Required []string `json:"required,omitempty"`
	}
	ToolParameters struct {
		Type       string                  `json:"type"`
		Properties map[string]ToolProperty `json:"properties"`
		Required   []string                `json:"required"`
	}
	ToolFunctionDef struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  ToolParameters `json:"parameters"`
	}
	ToolDef struct {
		Type     string          `json:"type"`
		Function ToolFunctionDef `json:"function"`
	}
	chatRequest struct {
		Model         string             `json:"model"`
		Messages      []Message          `json:"messages"`
		Stream        bool               `json:"stream"`
		Tools         []ToolDef          `json:"tools,omitempty"`
		StreamOptions *chatStreamOptions `json:"stream_options,omitempty"`
		// ReasoningEffort is the operator's effort selector passed through to
		// the endpoint verbatim (Task 9.4): nil omits the field entirely —
		// an endpoint that rejects the value surfaces its error on the turn,
		// never mapped to a different value.
		ReasoningEffort *string `json:"reasoning_effort,omitempty"`
		// MaxTokens is the completion budget. Zero omits the field so a
		// caller that does not set one keeps the server default.
		MaxTokens int `json:"max_tokens,omitempty"`
	}
	chatStreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	}
	// UsageInfo mirrors the OpenAI-compatible `usage` block on chat completion
	// responses (non-streaming always; streaming only when include_usage is
	// requested). Telemetry only — nothing in the loop reads it.
	UsageInfo struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	}
	responsesRequest struct {
		Model  string             `json:"model"`
		Input  []interface{}      `json:"input"`
		Stream bool               `json:"stream"`
		Tools  []responsesToolDef `json:"tools,omitempty"`
	}
	responsesToolDef struct {
		Type        string      `json:"type"`
		Name        string      `json:"name"`
		Description string      `json:"description"`
		Parameters  interface{} `json:"parameters,omitempty"`
	}
	anthropicRequest struct {
		Model     string             `json:"model"`
		MaxTokens int                `json:"max_tokens"`
		System    interface{}        `json:"system,omitempty"`
		Messages  []anthropicMessage `json:"messages"`
		Stream    bool               `json:"stream"`
		Tools     []anthropicTool    `json:"tools,omitempty"`
	}
	anthropicMessage struct {
		Role    string      `json:"role"`
		Content interface{} `json:"content"`
	}
	anthropicContentBlock struct {
		Type      string      `json:"type"`
		Text      string      `json:"text,omitempty"`
		ID        string      `json:"id,omitempty"`
		Name      string      `json:"name,omitempty"`
		Input     interface{} `json:"input,omitempty"`
		ToolUseID string      `json:"tool_use_id,omitempty"`
		Content   string      `json:"content,omitempty"`
	}
	anthropicTool struct {
		Name        string      `json:"name"`
		Description string      `json:"description"`
		InputSchema interface{} `json:"input_schema"`
	}
	anthropicResponse struct {
		Content    []anthropicResponseBlock `json:"content"`
		StopReason string                   `json:"stop_reason"`
	}
	anthropicResponseBlock struct {
		Type  string          `json:"type"`
		Text  string          `json:"text,omitempty"`
		ID    string          `json:"id,omitempty"`
		Name  string          `json:"name,omitempty"`
		Input json.RawMessage `json:"input,omitempty"`
	}
	anthropicStreamEvent struct {
		Type         string `json:"type"`
		Index        int    `json:"index"`
		ContentBlock *struct {
			Type  string          `json:"type"`
			ID    string          `json:"id,omitempty"`
			Name  string          `json:"name,omitempty"`
			Text  string          `json:"text,omitempty"`
			Input json.RawMessage `json:"input,omitempty"`
		} `json:"content_block,omitempty"`
		Delta *struct {
			Type        string `json:"type"`
			Text        string `json:"text,omitempty"`
			PartialJSON string `json:"partial_json,omitempty"`
			StopReason  string `json:"stop_reason,omitempty"`
		} `json:"delta,omitempty"`
	}
	streamChunk struct {
		Choices []struct {
			Delta struct {
				Content   string                `json:"content"`
				ToolCalls []streamToolCallDelta `json:"tool_calls"`
			} `json:"delta"`
			// FinishReason is null on content chunks and set on the last
			// chunk ("stop", "length", "tool_calls"). A pointer so JSON null
			// does not fail the decode.
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage *UsageInfo `json:"usage,omitempty"`
	}
	// streamToolCallDelta is one OpenAI tool-call fragment. Arguments arrive
	// in pieces and are concatenated by index.
	streamToolCallDelta struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	inferenceStreamEvent struct {
		Content      string
		ToolCalls    []ToolCall
		Usage        *UsageInfo
		FinishReason string
		Err          error
	}
	// chatMessage is one assistant turn from an OpenAI-compatible
	// chat completion. Content accepts a string, null (tool-call turns
	// from LiteLLM and OpenAI), or an array of text parts.
	chatMessage struct {
		Role      string     `json:"role"`
		Content   string     `json:"content"`
		ToolCalls []ToolCall `json:"tool_calls"`
	}
	// chatChoice accepts the OpenAI/LiteLLM key "message" and the
	// capital "Message" the in-repo stubs still emit.
	chatChoice struct {
		Message      chatMessage `json:"-"`
		FinishReason string      `json:"-"`
	}
	chatResponse struct {
		Choices []chatChoice `json:"choices"`
		Usage   *UsageInfo   `json:"usage,omitempty"`
		// FinishReason is the first choice's finish_reason ("stop",
		// "length", "tool_calls"). Empty when the server omitted it.
		FinishReason string `json:"-"`
	}
	responsesOutputText struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	responsesOutputItem struct {
		ID        string                `json:"id"`
		Type      string                `json:"type"`
		Role      string                `json:"role"`
		Name      string                `json:"name"`
		CallID    string                `json:"call_id"`
		Arguments string                `json:"arguments"`
		Content   []responsesOutputText `json:"content"`
	}
	responsesResponse struct {
		Output []responsesOutputItem `json:"output"`
	}
	MessageRequest struct {
		Content   string `json:"content"`
		SessionID string `json:"session_id"`
	}
	SSEChunk struct {
		Type      string      `json:"type"`
		Content   string      `json:"content,omitempty"`
		Tool      string      `json:"tool,omitempty"`
		Args      interface{} `json:"args,omitempty"`
		Result    interface{} `json:"result,omitempty"`
		Done      bool        `json:"done"`
		SessionID string      `json:"session_id,omitempty"`
	}
	PrRef struct {
		Owner string `json:"owner"`
		Repo  string `json:"repo"`
		Index int    `json:"index"`
	}
	agentWorkspaceState struct {
		CurrentPR         *PrRef `json:"current_pr,omitempty"`
		CurrentReviewFile string `json:"current_review_file,omitempty"`
	}
)
