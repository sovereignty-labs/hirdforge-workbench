package agent

// Session streaming event hooks — the product event kinds of
// WORKBENCH_MAIN_TOOL_SPEC §3.2 (text_delta, tool_start, tool_end,
// held_step, done). Added in sub-PR 4 (spec §6 item 4) as a purely
// additive surface: the k8s shell never sets Deps.Events and is
// therefore untouched by this file.

// EventKind is a §3.2 streaming event kind.
type EventKind string

const (
	EventTextDelta EventKind = "text_delta"
	EventToolStart EventKind = "tool_start"
	EventToolEnd   EventKind = "tool_end"
	// EventHeldStep is defined for the policy seam (sub-PR 5 / Phase 3);
	// nothing emits it until an operator gate exists.
	EventHeldStep EventKind = "held_step"
	// EventPlan carries the session's current plan (the todo tool's whole-list
	// rewrite) to the product. Emitted only when a plan exists, so a session
	// that never planned never sees the frame.
	EventPlan EventKind = "plan"
	EventDone EventKind = "done"
)

// EventSink receives session events on the session goroutine.
type EventSink func(Event)

// Event is one §3.2 stream event for a session. Kind selects which fields
// carry meaning: text_delta -> Text; tool_start -> Tool, Args; tool_end ->
// Tool, Result; done -> Final, Err. Sinks run on the session goroutine and
// must not block the loop; fan-out to slower consumers is the subscriber's
// job.
type Event struct {
	Kind      EventKind
	SessionID string
	TaskID    string
	Text      string      // text_delta
	Tool      string      // tool_start / tool_end
	Args      interface{} // tool_start
	Summary   string      // held_step: description of a non-tool effect (sub-PR 5)
	Result    interface{} // tool_end
	Final     string      // done: final assistant content
	Err       string      // done: non-empty when the run returned an error
}

// eventFromChunk maps an emitted SSE chunk onto the §3.2 vocabulary.
// ok=false means the chunk carries no product-event meaning; the chunk
// still flows to the original emit unchanged.
func eventFromChunk(chunk interface{}, sessionID, taskID string) (Event, bool) {
	c, ok := chunk.(SSEChunk)
	if !ok {
		return Event{}, false
	}
	base := Event{SessionID: sessionID, TaskID: taskID}
	switch c.Type {
	case "content":
		if c.Content == "" {
			return Event{}, false
		}
		base.Kind, base.Text = EventTextDelta, c.Content
		return base, true
	case "tool_call":
		base.Kind, base.Tool, base.Args = EventToolStart, c.Tool, c.Args
		return base, true
	case "tool_result":
		base.Kind, base.Tool, base.Result = EventToolEnd, c.Tool, c.Result
		return base, true
	case "plan":
		base.Kind, base.Args = EventPlan, c.Result
		return base, true
	}
	return Event{}, false
}
