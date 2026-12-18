package agent

import (
	"encoding/json"
	"strings"
)

func convertToolDefsForResponses(defs []ToolDef) []responsesToolDef {
	out := make([]responsesToolDef, len(defs))
	for i, d := range defs {
		out[i] = responsesToolDef{
			Type:        d.Type,
			Name:        d.Function.Name,
			Description: d.Function.Description,
			Parameters:  d.Function.Parameters,
		}
	}
	return out
}

func convertMessagesForResponses(msgs []Message) []interface{} {
	out := make([]interface{}, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			if strings.TrimSpace(m.Content) != "" {
				out = append(out, map[string]string{"role": "assistant", "content": m.Content})
			}
			for _, tc := range m.ToolCalls {
				out = append(out, map[string]string{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Function.Name,
					"arguments": tc.Function.Arguments,
				})
			}
			continue
		}
		if m.Role == "tool" {
			out = append(out, map[string]string{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  m.Content,
			})
			continue
		}
		out = append(out, map[string]string{"role": m.Role, "content": m.Content})
	}
	return out
}

func convertMessagesForAnthropic(msgs []Message) (systemPrompt interface{}, converted []anthropicMessage) {
	systemParts := []string{}
	out := make([]anthropicMessage, 0, len(msgs))
	appendToolResult := func(m Message) {
		block := anthropicContentBlock{
			Type:      "tool_result",
			ToolUseID: strings.TrimSpace(m.ToolCallID),
			Content:   m.Content,
		}
		if len(out) > 0 && out[len(out)-1].Role == "user" {
			if blocks, ok := out[len(out)-1].Content.([]anthropicContentBlock); ok {
				out[len(out)-1].Content = append(blocks, block)
				return
			}
		}
		out = append(out, anthropicMessage{
			Role:    "user",
			Content: []anthropicContentBlock{block},
		})
	}

	for _, m := range msgs {
		switch m.Role {
		case "system":
			if text := strings.TrimSpace(m.Content); text != "" {
				systemParts = append(systemParts, text)
			}
		case "user":
			out = append(out, anthropicMessage{Role: "user", Content: m.Content})
		case "assistant":
			if len(m.ToolCalls) == 0 {
				out = append(out, anthropicMessage{Role: "assistant", Content: m.Content})
				continue
			}
			blocks := []anthropicContentBlock{}
			if strings.TrimSpace(m.Content) != "" {
				blocks = append(blocks, anthropicContentBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				argText := strings.TrimSpace(tc.Function.Arguments)
				argRaw := json.RawMessage("{}")
				if argText != "" && json.Valid([]byte(argText)) {
					argRaw = json.RawMessage(argText)
				}
				blocks = append(blocks, anthropicContentBlock{
					Type:  "tool_use",
					ID:    tc.ID,
					Name:  tc.Function.Name,
					Input: argRaw,
				})
			}
			out = append(out, anthropicMessage{Role: "assistant", Content: blocks})
		case "tool":
			appendToolResult(m)
		}
	}
	if len(out) == 0 {
		out = append(out, anthropicMessage{Role: "user", Content: "Hello"})
	}
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Role != "user" {
			continue
		}
		if text, ok := out[i].Content.(string); ok {
			out[i].Content = []map[string]interface{}{{
				"type": "text",
				"text": text,
				"cache_control": map[string]string{
					"type": "ephemeral",
				},
			}}
		}
		break
	}
	systemText := strings.Join(systemParts, "\n")
	if strings.TrimSpace(systemText) != "" {
		systemPrompt = []map[string]interface{}{{
			"type": "text",
			"text": systemText,
			"cache_control": map[string]string{
				"type": "ephemeral",
			},
		}}
	}
	return systemPrompt, out
}

func convertToolDefsForAnthropic(defs []ToolDef) []anthropicTool {
	out := make([]anthropicTool, len(defs))
	for i, d := range defs {
		out[i] = anthropicTool{
			Name:        d.Function.Name,
			Description: d.Function.Description,
			InputSchema: d.Function.Parameters,
		}
	}
	return out
}
