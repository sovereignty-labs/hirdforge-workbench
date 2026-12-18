package agent

import (
	"context"
	"fmt"
	"strings"
)

// Fitting a long turn into the model's window.
//
// The sliding window in compaction.go drops whole groups of messages, and a
// group starts at a user message. A single turn — one request, then many
// rounds of assistant tool calls and tool results — is one group, so that
// window never engages inside a turn. What fills the context there is tool
// output: a file read, a test log. Left alone, a long turn runs into the
// provider's "context length exceeded" and dies.
//
// Tool results can be shrunk without breaking the conversation's structure:
// the assistant's call and the matching tool message both stay, and only the
// old output's text is replaced by a note. That is what this does, oldest
// first, leaving the most recent rounds whole.

const (
	// elideKeepRecent is how many of the newest messages are never touched:
	// the rounds the model is reasoning from right now.
	elideKeepRecent = 6
	// elideMinChars: a tool output shorter than this is not worth dropping.
	elideMinChars = 1500
	// maxContextOverflowRetries bounds how often one model call is retried
	// after the provider rejects it as too long.
	maxContextOverflowRetries = 2
)

const elidedPrefix = "[tool output dropped to fit the context window"

// messagesChars is the size of the conversation as sent, in characters.
func messagesChars(messages []Message) int {
	n := 0
	for _, m := range messages {
		n += len(m.Content)
		for _, tc := range m.ToolCalls {
			n += len(tc.Function.Arguments)
		}
	}
	return n
}

// elideOldToolOutputs replaces the text of old tool results, oldest first,
// until the conversation is at most budgetChars. It returns the messages to
// send and how many outputs it dropped. The input slice is not modified.
// budgetChars <= 0 does nothing.
func elideOldToolOutputs(ctx context.Context, messages []Message, budgetChars int, agentName, sessionID, taskID string) ([]Message, int) {
	if budgetChars <= 0 {
		return messages, 0
	}
	total := messagesChars(messages)
	if total <= budgetChars {
		return messages, 0
	}
	last := len(messages) - elideKeepRecent
	var out []Message
	elided, before := 0, total
	for i := 1; i < last && total > budgetChars; i++ {
		m := messages[i]
		if m.Role != "tool" || len(m.Content) < elideMinChars || strings.HasPrefix(m.Content, elidedPrefix) {
			continue
		}
		if out == nil {
			out = append([]Message(nil), messages...)
		}
		note := fmt.Sprintf("%s: %d characters. Run the tool again if you need this output.]", elidedPrefix, len(m.Content))
		total -= len(m.Content) - len(note)
		out[i].Content = note
		elided++
	}
	if elided == 0 {
		return messages, 0
	}
	fields := map[string]interface{}{
		"agent": agentName, "session_id": sessionID, "task_id": taskID,
		"elided": elided, "chars_before": before, "chars_after": total, "budget_chars": budgetChars,
	}
	LogJSON("info", "tool_outputs_elided", fields)
	noteDegrade(ctx, "tool_outputs_elided", map[string]interface{}{
		"elided": elided, "chars_before": before, "chars_after": total, "budget_chars": budgetChars,
	})
	return out, elided
}
