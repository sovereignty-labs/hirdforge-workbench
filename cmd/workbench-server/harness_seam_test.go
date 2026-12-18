package main

import (
	"context"
	"net/http"
	"sync"
	"testing"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
)

// fakeHarness stands in for a plugin harness (H1 seam test): it records the
// specs it was given and drives the turn only through the typed TurnIO.
type fakeHarness struct {
	mu        sync.Mutex
	specs     []harness.TurnSpec
	decisions []agentpolicy.Verdict
}

func (f *fakeHarness) ID() string { return "fake" }

func (f *fakeHarness) Probe(context.Context) (harness.Info, error) {
	return harness.Info{ID: "fake", Driver: "test"}, nil
}

func (f *fakeHarness) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
	d, err := io.Decide(ctx, agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "exec", Args: map[string]any{"command": "ls"}})
	f.mu.Lock()
	f.specs = append(f.specs, spec)
	if err == nil {
		f.decisions = append(f.decisions, d.Verdict)
	}
	f.mu.Unlock()
	io.Thought("considering")
	io.ToolStart(harness.ToolStart{CallID: "acp:1", Tool: "bash", ArgsExcerpt: `{"command":"ls"}`})
	io.ToolEnd(harness.ToolEnd{CallID: "acp:1", Tool: "bash", OK: true, ResultExcerpt: "README.md", DurationMS: 3, Summary: "README.md", Command: "ls"})
	io.Unrouted(harness.Unrouted{CallID: "acp:2", Kind: "edit", Title: "write notes.txt"})
	io.Text("fake ")
	io.Text("reply")
	return harness.TurnResult{Final: "fake reply " + spec.Prompt}, nil
}

// TestHarnessSeamIsTheTurnPath: the registered harness runs every turn. Its
// typed TurnIO calls become the same durable transcript and tool lines a
// reload renders, Decide reaches the session's tiered policy, Unrouted is in
// the event log, and the second turn's spec carries the first as history.
func TestHarnessSeamIsTheTurnPath(t *testing.T) {
	repo := newCommittedRepo(t)
	// The server resolves an endpoint for every turn; the fake never calls it.
	stub := newStubModel(t, 0)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	fake := &fakeHarness{}
	h.srv.harnesses[harness.NativeID] = fake

	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid, wt := str(th, "id"), str(th, "worktree_path")

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "one"})
	if code != http.StatusAccepted {
		t.Fatalf("post one: %d %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))
	_, ses = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "two"})
	waitTerminal(t, h, str(ses, "id"))

	fake.mu.Lock()
	specs, verdicts := fake.specs, fake.decisions
	fake.mu.Unlock()
	if len(specs) != 2 {
		t.Fatalf("harness ran %d turns, want 2", len(specs))
	}
	if specs[0].Workdir != wt || specs[0].Prompt != "one" || specs[0].ThreadID != tid || specs[0].TurnID == "" {
		t.Fatalf("turn 1 spec = %+v", specs[0])
	}
	if specs[0].Mode != "standard" || specs[0].Model == "" {
		t.Fatalf("turn 1 selectors = mode %q model %q", specs[0].Mode, specs[0].Model)
	}
	if len(specs[0].History) != 0 || len(specs[1].History) != 2 {
		t.Fatalf("history lens = %d, %d; want 0, 2", len(specs[0].History), len(specs[1].History))
	}
	if specs[1].History[1].Role != "assistant" || specs[1].History[1].Content != "fake reply one" {
		t.Fatalf("turn 2 history = %+v", specs[1].History)
	}
	for i, v := range verdicts {
		if v != agentpolicy.VerdictAllow {
			t.Fatalf("decide %d: verdict %q, want allow (ls is free in standard)", i, v)
		}
	}

	code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("messages: %d", code)
	}
	assertTexts(t, body, []string{"one", "fake reply one", "two", "fake reply two"})
	turns, _ := body["turns"].([]any)
	lines, _ := turns[0].(map[string]any)["tool_lines"].([]any)
	if len(lines) != 2 {
		t.Fatalf("turn 1 tool lines = %v, want start+end", lines)
	}
	start := lines[0].(map[string]any)
	end := lines[1].(map[string]any)
	sp, _ := start["payload"].(map[string]any)
	ep, _ := end["payload"].(map[string]any)
	if str(start, "kind") != "tool_start" || str(sp, "call_id") != "acp:1" || str(sp, "tool") != "bash" {
		t.Fatalf("tool_start line = %v", start)
	}
	if str(end, "kind") != "tool_end" || ep["ok"] != true {
		t.Fatalf("tool_end line = %v", end)
	}
	waitForEvent(t, h, "harness.unrouted_effect")
}

func assertTexts(t *testing.T, body map[string]any, want []string) {
	t.Helper()
	msgs, _ := body["messages"].([]any)
	if len(msgs) != len(want) {
		t.Fatalf("messages = %v, want %d", msgs, len(want))
	}
	for i, m := range msgs {
		if got := str(m.(map[string]any), "text"); got != want[i] {
			t.Errorf("message %d = %q, want %q", i, got, want[i])
		}
	}
}

// The native harness refuses a TurnIO that is not the server's: it needs
// the session internals, and must say so rather than run half-wired.
func TestNativeHarnessNeedsSessionIO(t *testing.T) {
	n := &nativeHarness{}
	if _, err := n.RunTurn(context.Background(), harness.TurnSpec{}, nil); err != errNativeNeedsSessionIO {
		t.Fatalf("err = %v, want errNativeNeedsSessionIO", err)
	}
}

var _ agent.EventSink = (&sessionTurnIO{}).AgentEvent
