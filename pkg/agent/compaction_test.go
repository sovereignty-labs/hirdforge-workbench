package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// buildHistory makes a system Message, a task statement, then n filler
// user/assistant pairs — the shape of a long one-shot run.
func buildHistory(n int) []Message {
	msgs := []Message{
		{Role: "system", Content: "PERSONA + PROCEDURE"},
		{Role: "user", Content: "TASK: add the Foo helper. DONE WHEN: PR opened."},
	}
	for i := 0; i < n; i++ {
		msgs = append(msgs,
			Message{Role: "assistant", Content: "step"},
			Message{Role: "user", Content: "tool result"},
		)
	}
	return msgs
}

// TestCompactionPinsTaskStatement is the P3.3 correctness fix: on a long TASK-mode
// run the sliding window must never drop the task statement. Before this, only
// messages[0] (the generic procedure) was pinned, so the agent could keep "how to
// work" while losing "what to do".
func TestCompactionPinsTaskStatement(t *testing.T) {
	msgs := buildHistory(40)
	out := compactIfNeeded(msgs, 10, "Builder", "sess-1", "task-1")

	if len(out) >= len(msgs) {
		t.Fatalf("expected compaction to drop messages: in=%d out=%d", len(msgs), len(out))
	}
	if out[0].Content != "PERSONA + PROCEDURE" {
		t.Fatalf("system prompt not pinned: %q", out[0].Content)
	}
	if !strings.Contains(out[1].Content, "TASK: add the Foo helper") {
		t.Fatalf("TASK STATEMENT was trimmed away — the agent lost its requirements: %q", out[1].Content)
	}
}

// TestCompactionAnnouncesTheLoss pins the observability half: a dropped span is
// never silent — the model is told, so it re-reads instead of reasoning from a
// hole (doctrine: degrade never silently).
func TestCompactionAnnouncesTheLoss(t *testing.T) {
	out := compactIfNeeded(buildHistory(40), 10, "Builder", "sess-2", "task-2")
	last := out[len(out)-1]
	if last.Role != "user" || !strings.Contains(last.Content, "Context limit reached") {
		t.Fatalf("compaction must announce the loss to the model, got %q: %q", last.Role, last.Content)
	}
	for _, want := range []string{"were dropped", "do not assume", "re-read"} {
		if !strings.Contains(last.Content, want) {
			t.Errorf("notice missing %q: %q", want, last.Content)
		}
	}
}

// TestCompactionNoOpUnderBudget: below the threshold nothing is touched — no
// dropped context, no spurious notice.
func TestCompactionNoOpUnderBudget(t *testing.T) {
	msgs := buildHistory(2)
	out := compactIfNeeded(msgs, 20, "Builder", "sess-3", "task-3")
	if len(out) != len(msgs) {
		t.Fatalf("under budget must be a no-op: in=%d out=%d", len(msgs), len(out))
	}
	// Disabled budget is also a no-op.
	if got := compactIfNeeded(buildHistory(40), 0, "Builder", "sess-3", "task-3"); len(got) != len(buildHistory(40)) {
		t.Fatal("maxContext=0 must disable compaction entirely")
	}
}

// TestCompactionConversationModePinsSystemOnly: outside task mode (no taskID)
// there is no task statement to protect, so only the system prompt is pinned.
func TestCompactionConversationModePinsSystemOnly(t *testing.T) {
	out := compactIfNeeded(buildHistory(40), 10, "chuck", "sess-4", "")
	if out[0].Content != "PERSONA + PROCEDURE" {
		t.Fatalf("system prompt not pinned: %q", out[0].Content)
	}
	if strings.Contains(out[len(out)-1].Content, "task statement") {
		t.Error("conversation mode should not claim a pinned task statement")
	}
}

// An interactive turn (no task id) has no pinned task slot: the operator's
// request sits after the thread's earlier history. Compaction must not leave
// the turn without it.
func TestCompactionKeepsTheTurnsRequest(t *testing.T) {
	const request = "Rename the config loader and update every caller."
	msgs := []Message{{Role: "system", Content: "system prompt"}}
	// Earlier turns of the thread.
	for i := 0; i < 6; i++ {
		msgs = append(msgs, Message{Role: "user", Content: fmt.Sprintf("older request %d", i)}, Message{Role: "assistant", Content: fmt.Sprintf("older reply %d", i)})
	}
	msgs = append(msgs, Message{Role: "user", Content: request})
	hasRequest := func(ms []Message) bool {
		for _, m := range ms {
			if m.Role == "user" && m.Content == request {
				return true
			}
		}
		return false
	}

	// A long turn: tool rounds pile up and the window slides repeatedly.
	for round := 0; round < 60; round++ {
		msgs = append(msgs,
			Message{Role: "assistant", Content: fmt.Sprintf("step %d", round)},
			Message{Role: "user", Content: fmt.Sprintf("tool result %d", round)})
		msgs = compactKeepingRequest(context.Background(), msgs, 10, "workbench", "sess-keep", "", request)
		if !hasRequest(msgs) {
			t.Fatalf("round %d: the turn's request was compacted away", round)
		}
		if msgs[0].Role != "system" {
			t.Fatalf("round %d: the system prompt moved", round)
		}
	}

	// The same slide without the pin does lose it — the behavior being fixed.
	plain := []Message{{Role: "system", Content: "system prompt"}, {Role: "user", Content: request}}
	for round := 0; round < 60; round++ {
		plain = append(plain,
			Message{Role: "assistant", Content: fmt.Sprintf("step %d", round)},
			Message{Role: "user", Content: fmt.Sprintf("tool result %d", round)})
		plain = compactIfNeeded(plain, 10, "workbench", "sess-plain", "")
	}
	if hasRequest(plain) {
		t.Fatal("expected plain compaction to drop the request; the pin test above would be vacuous")
	}

	// No request to keep: nothing is inserted.
	out := compactKeepingRequest(context.Background(), buildHistory(40), 10, "workbench", "sess-none", "", "")
	for _, m := range out {
		if m.Content == "" && m.Role == "user" {
			t.Fatal("an empty request was inserted")
		}
	}
}
