package agent

import (
	"strconv"
	"strings"
)

func truncateSessionStateText(text string, maxChars int) string {
	text = strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	if maxChars <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= maxChars {
		return text
	}
	return string(runes[:maxChars])
}

func identifyMessageGroups(history []Message) [][]Message {
	if len(history) == 0 {
		return nil
	}
	groups := make([][]Message, 0, len(history))
	current := make([]Message, 0, 4)
	currentHasUser := false
	for _, msg := range history {
		if msg.Role == "user" && currentHasUser && len(current) > 0 {
			groups = append(groups, current)
			current = make([]Message, 0, 4)
			currentHasUser = false
		}
		current = append(current, msg)
		if msg.Role == "user" {
			currentHasUser = true
		}
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	return groups
}

func extractRawSessionState(history []Message, agentName string) string {
	if len(history) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Agent: ")
	b.WriteString(agentName)
	b.WriteString("\nMessages: ")
	b.WriteString(strconv.Itoa(len(history)))
	b.WriteString("\n\n")
	for _, msg := range history {
		switch msg.Role {
		case "system":
			continue
		case "user":
			content := truncateSessionStateText(msg.Content, 200)
			if content == "" {
				continue
			}
			b.WriteString("TASK: ")
			b.WriteString(content)
			b.WriteString("\n")
		case "assistant":
			if len(msg.ToolCalls) > 0 {
				for _, tc := range msg.ToolCalls {
					b.WriteString("CALLED: ")
					b.WriteString(strings.TrimSpace(tc.Function.Name))
					b.WriteString("(")
					b.WriteString(truncateSessionStateText(tc.Function.Arguments, 50))
					b.WriteString(")\n")
				}
				continue
			}
			content := truncateSessionStateText(msg.Content, 150)
			if content == "" {
				continue
			}
			b.WriteString("RESPONSE: ")
			b.WriteString(content)
			b.WriteString("\n")
		case "tool":
			content := truncateSessionStateText(msg.Content, 100)
			if content == "" {
				continue
			}
			b.WriteString("RESULT: ")
			b.WriteString(content)
			b.WriteString("\n")
		}
	}
	raw := b.String()
	if len(raw) > 2000 {
		raw = raw[:2000]
	}
	return raw
}
