package main

import (
	"context"
	"fmt"
	"time"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
)

// sessionTurnIO is the server's one harness.TurnIO (HARNESS_PLUGINS_DESIGN
// §4): every harness writes through the session's mapper and meets the
// session's tiered policy, so the frames and the approval queue are the same
// whichever loop runs the turn.
//
// It also carries the session internals the native harness needs (the host
// for the task tool, the concrete policy for MCP discovery). Those are not
// part of the contract; only the in-tree driver reaches for them.
type sessionTurnIO struct {
	server *Server
	host   *sessionHost
	ses    Session
	turnID string
	mapper *sessionMapper
	policy *tieredPolicy
}

var _ harness.TurnIO = (*sessionTurnIO)(nil)

// The frames a foreign-protocol driver adds (§5.2). Additive: an older
// client ignores kinds it does not know.
type payloadThoughtDelta struct {
	Delta string `json:"delta"`
}

type payloadPlan struct {
	Entries []harness.PlanEntry `json:"entries"`
}

type payloadUnrouted struct {
	CallID string `json:"call_id"`
	Kind   string `json:"kind"`
	Title  string `json:"title"`
}

func (t *sessionTurnIO) AgentEvent(e agent.Event) { t.mapper.sink(e) }

func (t *sessionTurnIO) Text(delta string) {
	t.mapper.emit(t.ses.ID, "text_delta", payloadTextDelta{Delta: delta})
}

func (t *sessionTurnIO) Thought(delta string) {
	t.mapper.addThought(delta)
	t.mapper.emit(t.ses.ID, "thought_delta", payloadThoughtDelta{Delta: delta})
}

func (t *sessionTurnIO) ToolStart(ts harness.ToolStart) {
	callID := t.mapper.claimCallID(ts.CallID)
	t.mapper.emit(t.ses.ID, "tool_start", payloadToolStart{
		CallID:      callID,
		Tool:        ts.Tool,
		ArgsExcerpt: truncate(ts.ArgsExcerpt),
		StartedAt:   time.Now().UTC().Format(time.RFC3339),
		DecisionID:  ts.DecisionID,
		AutoReview:  ts.AutoReview,
	})
}

func (t *sessionTurnIO) ToolEnd(te harness.ToolEnd) {
	rawOut := te.ResultExcerpt
	if rawOut == "" {
		rawOut = te.Summary
	}
	t.mapper.recordCheckCall(te.CallID, te.Tool, te.Command, te.OK, rawOut)
	exitCode := te.ExitCode
	timedOut := te.TimedOut
	if isHostExecTool(te.Tool) && exitCode == nil && !timedOut && te.ResultExcerpt != "" {
		if ec, to, _, parsed := parseHostExecMeta(te.ResultExcerpt); parsed {
			exitCode = ec
			timedOut = to
		}
	}
	errText := ""
	if te.Error != "" {
		errText = truncateFailure(te.Error)
	}
	resExcerpt := truncateToolOutput(te.ResultExcerpt, te.OK)
	summary := truncateToolOutput(te.Summary, te.OK)
	if !te.OK && summary == "" {
		summary = resExcerpt
	}
	t.mapper.emit(t.ses.ID, "tool_end", payloadToolEnd{
		CallID:        te.CallID,
		Tool:          te.Tool,
		OK:            te.OK,
		ResultExcerpt: resExcerpt,
		Error:         errText,
		ExitCode:      exitCode,
		TimedOut:      timedOut,
		DurationMS:    te.DurationMS,
		Evidence: toolEvidence{
			Summary: summary,
			Command: te.Command,
			Path:    te.Path,
		},
		Unrouted:   te.Unrouted,
		AutoReview: te.AutoReview,
	})
}

func (t *sessionTurnIO) Plan(p harness.Plan) {
	t.mapper.setPlan(p.Entries)
	t.mapper.emit(t.ses.ID, "plan", payloadPlan{Entries: p.Entries})
}

// persistTurnAside writes the turn's thought, its latest plan, and its
// verifiable TurnReceipt into the durable log, once, so a reload renders the
// exact same state as the live turn. They are not message rows: the assistant
// text stays the reply alone.
func (s *Server) persistTurnAside(ses Session, m *sessionMapper) {
	text, plan, hasPlan := m.aside()
	if text != "" {
		s.event("thought", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID}, map[string]any{"text": text})
	}
	if hasPlan {
		s.event("plan", eventRefs{threadID: ses.ThreadID, sessionID: ses.ID}, map[string]any{"entries": plan})
	}
	if receipt := m.finalizeReceipt(); receipt != nil {
		s.durableToolEvent(ses.ThreadID, ses.ID, "turn.receipt", receipt)
	}
}

// Unrouted is loud twice over: a frame on the thread stream and a durable
// event in the log (§6.2).
func (t *sessionTurnIO) Unrouted(u harness.Unrouted) {
	t.mapper.emit(t.ses.ID, "unrouted_effect", payloadUnrouted(u))
	t.server.event("harness.unrouted_effect", eventRefs{threadID: t.ses.ThreadID, sessionID: t.ses.ID},
		map[string]any{"call_id": u.CallID, "kind": u.Kind, "title": u.Title})
}

func (t *sessionTurnIO) Decide(ctx context.Context, e agentpolicy.Effect) (agentpolicy.Decision, error) {
	return t.policy.Decide(ctx, e)
}

func (t *sessionTurnIO) Steers() []string {
	// Wave 2B: when the operator's active voice call flagged this running
	// turn, every steered follow-up is a spoken line the model answers
	// aloud — wrap them with the brevity hint. The durable transcript keeps
	// the exact words; only the model-facing steer lines change. The flag
	// survives until a non-empty drain consumes it (the harness may poll
	// Steers() several times before the steer lands).
	if lines := t.server.consumeSteers(t.host, t.ses.ThreadID, t.turnID, t.ses.ID); len(lines) > 0 {
		if t.server.voiceCalls.take(t.ses.ID) {
			for i, line := range lines {
				lines[i] = voicePrompt(line)
			}
		}
		return lines
	}
	return nil
}

func (t *sessionTurnIO) SteerNotify() <-chan struct{} {
	if ch := t.host.steerNotify(); ch != nil {
		return ch
	}
	return nil
}

// VoiceNotify wakes the driver when a voice_call follow-up lands (Wave 2B).
func (t *sessionTurnIO) VoiceNotify() {
	t.host.voiceNotify()
}

// claimCallID takes the next call slot for a typed tool_start. The counter
// still advances, so done's tool_calls evidence counts every call. A driver
// that has its own ids keeps them; otherwise the counter names the call.
func (m *sessionMapper) claimCallID(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.callSeq++
	if id != "" {
		return id
	}
	return fmt.Sprintf("c%d", m.callSeq)
}
