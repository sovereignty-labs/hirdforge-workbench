package agent

import (
	"context"
	"strings"
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// TestEventSinkStreamsSessionEvents drives a stubbed session (one tool call,
// then a completion-signal answer) with Deps.Events installed and asserts the
// §3.2 kinds arrive in order: tool_start, tool_end, text_delta..., done — and
// that done carries the run's final content.
func TestEventSinkStreamsSessionEvents(t *testing.T) {
	srv := newStubInferenceServer(t,
		stubToolCall("gitea", `{"action":"create-pr","repo":"kit/hirdforge","head":"fix/widget","title":"Fix widget"}`),
		stubContent("Done. Opened the PR: "+fakePRURL),
	)
	var got []Event
	deps := harnessDeps(srv)
	deps.Events = func(ev Event) { got = append(got, ev) }
	deps.Reg.Register(&fakeGiteaPRTool{})
	deps.Workspace = t.TempDir()

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-events", "", "Please create a PR for the widget fix.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var kinds []EventKind
	for _, ev := range got {
		kinds = append(kinds, ev.Kind)
	}
	want := []EventKind{EventToolStart, EventToolEnd, EventTextDelta, EventDone}
	if len(kinds) != len(want) {
		t.Fatalf("event kinds = %v, want %v", kinds, want)
	}
	for i, k := range want {
		if kinds[i] != k {
			t.Fatalf("event kinds = %v, want %v", kinds, want)
		}
	}
	if got[0].Tool != "gitea" || got[0].SessionID != "sess-events" {
		t.Errorf("tool_start = %+v, want tool=gitea session=sess-events", got[0])
	}
	if got[1].Tool != "gitea" || got[1].Result == nil {
		t.Errorf("tool_end = %+v, want tool=gitea with a result", got[1])
	}
	if !strings.Contains(got[2].Text, fakePRURL) {
		t.Errorf("text_delta = %q, want it to carry the PR URL", got[2].Text)
	}
	done := got[3]
	if done.Final != out || done.Err != "" {
		t.Errorf("done = {Final:%q Err:%q}, want Final == proc output %q and no error", done.Final, done.Err, out)
	}
}

// TestEventSinkNilIsExactPriorBehavior runs the same scenario with Events
// unset (the k8s shell's configuration) and asserts the session result is
// unchanged — the hook must be inert at nil.
func TestEventSinkNilIsExactPriorBehavior(t *testing.T) {
	srv := newStubInferenceServer(t,
		stubToolCall("gitea", `{"action":"create-pr","repo":"kit/hirdforge","head":"fix/widget","title":"Fix widget"}`),
		stubContent("Done. Opened the PR: "+fakePRURL),
	)
	deps := harnessDeps(srv)
	deps.Reg.Register(&fakeGiteaPRTool{})
	deps.Workspace = t.TempDir()

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-nohook", "", "Please create a PR for the widget fix.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, fakePRURL) {
		t.Errorf("nil-Events run output = %q, want the PR URL — hook changed behavior", out)
	}
}

// TestEventFromChunkIgnoresNonChunkPayloads guards the translation seam:
// foreign payload types (the a2a projector emits other shapes) must not
// produce events, and unknown SSE types pass through silently.
func TestEventFromChunkIgnoresNonChunkPayloads(t *testing.T) {
	if _, ok := eventFromChunk(map[string]string{"x": "y"}, "s", "t"); ok {
		t.Error("non-SSEChunk payload translated into an event")
	}
	if _, ok := eventFromChunk(SSEChunk{Type: "a2a_status"}, "s", "t"); ok {
		t.Error("a2a_status chunk should carry no §3.2 event")
	}
	if _, ok := eventFromChunk(SSEChunk{Type: "content", Content: ""}, "s", "t"); ok {
		t.Error("empty content chunk should produce no text_delta")
	}
	var _ toolpkg.Tool = &fakeGiteaPRTool{}
}
