package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

// LiteLLM and every OpenAI-compatible server send "message" (lowercase)
// and content: null on a tool-call turn. The in-repo stubs send "Message".
// Both have to decode, or a connected lane looks like an empty reply.
func TestChatResponseAcceptsOpenAIAndStubMessage(t *testing.T) {
	openai := []byte(`{
		"choices": [{
			"message": {
				"role": "assistant",
				"content": null,
				"tool_calls": [{
					"id": "call_1",
					"type": "function",
					"function": {"name": "write", "arguments": {"path": "a.txt", "content": "hi\n"}}
				}]
			}
		}]
	}`)
	var got chatResponse
	if err := json.Unmarshal(openai, &got); err != nil {
		t.Fatalf("openai body: %v", err)
	}
	if len(got.Choices) != 1 {
		t.Fatalf("choices = %d", len(got.Choices))
	}
	msg := got.Choices[0].Message
	if msg.Role != "assistant" || msg.Content != "" {
		t.Fatalf("message = %+v, want assistant with empty content", msg)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "write" {
		t.Fatalf("tool calls = %+v", msg.ToolCalls)
	}
	if !strings.Contains(msg.ToolCalls[0].Function.Arguments, `"path"`) || !strings.Contains(msg.ToolCalls[0].Function.Arguments, "a.txt") {
		t.Fatalf("object arguments were not kept as JSON: %s", msg.ToolCalls[0].Function.Arguments)
	}

	stub := []byte(`{"choices":[{"Message":{"role":"assistant","content":"ok","tool_calls":[{"id":"c","type":"function","function":{"name":"read","arguments":"{\"path\":\"b.txt\"}"}}]}}]}`)
	var stubGot chatResponse
	if err := json.Unmarshal(stub, &stubGot); err != nil {
		t.Fatalf("stub body: %v", err)
	}
	sm := stubGot.Choices[0].Message
	if sm.Content != "ok" || sm.ToolCalls[0].Function.Name != "read" || sm.ToolCalls[0].Function.Arguments != `{"path":"b.txt"}` {
		t.Fatalf("stub message = %+v", sm)
	}

	parts := []byte(`{"choices":[{"message":{"role":"assistant","content":[{"type":"text","text":"hello "},{"type":"text","text":"lanes"}]}}]}`)
	var partsGot chatResponse
	if err := json.Unmarshal(parts, &partsGot); err != nil {
		t.Fatalf("parts body: %v", err)
	}
	if partsGot.Choices[0].Message.Content != "hello lanes" {
		t.Fatalf("parts content = %q", partsGot.Choices[0].Message.Content)
	}
}
