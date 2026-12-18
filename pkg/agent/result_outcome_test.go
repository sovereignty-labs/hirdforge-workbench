package agent

import (
	"context"
	"testing"
)

func TestClassifyRunOutcome(t *testing.T) {
	cases := []struct {
		name    string
		content string
		reason  TerminationReason
		want    RunOutcome
	}{
		{
			name:    "pr_url",
			content: "Done. Opened http://gitea.local/kit/hirdforge/pulls/42 for review.",
			reason:  TerminationCompleted,
			want: RunOutcome{
				Kind:              OutcomePR,
				PRURL:             "http://gitea.local/kit/hirdforge/pulls/42",
				PRNumber:          42,
				TerminationReason: TerminationCompleted,
			},
		},
		{
			name:    "pr_number",
			content: "All set — PR #7 is up for review.",
			reason:  TerminationCompleted,
			want: RunOutcome{
				Kind:              OutcomePR,
				PRNumber:          7,
				TerminationReason: TerminationCompleted,
			},
		},
		{
			name:    "failed",
			content: "FAILED: the change does not build after three attempts.",
			reason:  TerminationNoActionableOutput,
			want: RunOutcome{
				Kind:              OutcomeFailed,
				FailedReason:      "the change does not build after three attempts.",
				TerminationReason: TerminationNoActionableOutput,
			},
		},
		{
			name:    "noop",
			content: "NOOP: the requested fix is already present on main.",
			reason:  TerminationCompleted,
			want: RunOutcome{
				Kind:              OutcomeNoop,
				NoopReason:        "the requested fix is already present on main.",
				TerminationReason: TerminationCompleted,
			},
		},
		{
			name:    "missing_signal",
			content: "I reviewed the code but have nothing conclusive to report.",
			reason:  TerminationCompleted,
			want: RunOutcome{
				Kind:              OutcomeUnknown,
				TerminationReason: TerminationCompleted,
			},
		},
		{
			name:    "degraded_termination_with_valid_content",
			content: "Opened http://gitea.local/kit/hirdforge/pulls/5",
			reason:  TerminationMaxTurns,
			want: RunOutcome{
				Kind:              OutcomePR,
				PRURL:             "http://gitea.local/kit/hirdforge/pulls/5",
				PRNumber:          5,
				TerminationReason: TerminationMaxTurns,
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ClassifyRunOutcome(c.content, c.reason)
			if got != c.want {
				t.Errorf("ClassifyRunOutcome(%q, %q) =\n  %+v\nwant\n  %+v", c.content, c.reason, got, c.want)
			}
		})
	}
}

// TestClassifyRunOutcomeAgreesWithCompletionDetection guards against drift
// between production completion detection (contentHasCompletionSignal) and the
// typed extraction (ClassifyRunOutcome). Both now read the same completion*Pattern
// source of truth; this test pins that agreement for one example of every signal
// form contentHasCompletionSignal accepts, plus a negative control.
func TestClassifyRunOutcomeAgreesWithCompletionDetection(t *testing.T) {
	signalForms := []struct {
		content  string
		wantKind OutcomeKind
	}{
		{"see http://gitea.local/kit/hirdforge/pulls/99", OutcomePR}, // PR URL
		{"merged as PR #99 already", OutcomePR},                      // PR #n
		{"FAILED: could not reproduce", OutcomeFailed},               // FAILED:
		{"NOOP: nothing to change", OutcomeNoop},                     // NOOP:
		{"FAILED:", OutcomeFailed},                                   // FAILED with no reason text
	}
	for _, f := range signalForms {
		// Whatever production detection accepts as a signal must classify to a
		// concrete (non-unknown) outcome of the expected kind.
		if !ContentHasCompletionSignal(f.content) {
			t.Errorf("ContentHasCompletionSignal(%q) = false; pattern source out of sync", f.content)
		}
		got := ClassifyRunOutcome(f.content, TerminationCompleted)
		if got.Kind == OutcomeUnknown {
			t.Errorf("ClassifyRunOutcome(%q) = unknown but detection accepts it (drift)", f.content)
		}
		if got.Kind != f.wantKind {
			t.Errorf("ClassifyRunOutcome(%q) kind = %q, want %q", f.content, got.Kind, f.wantKind)
		}
	}

	// Negative control: detection rejects it, and extraction returns unknown.
	const noSignal = "I looked around and am still thinking."
	if ContentHasCompletionSignal(noSignal) {
		t.Errorf("ContentHasCompletionSignal(%q) = true unexpectedly", noSignal)
	}
	if got := ClassifyRunOutcome(noSignal, TerminationCompleted); got.Kind != OutcomeUnknown {
		t.Errorf("ClassifyRunOutcome(%q) kind = %q, want unknown", noSignal, got.Kind)
	}
}

// TestE2EFakePRToolOutcomeIsPR drives the fake-PR-tool e2e path and asserts the
// result-extraction seam maps the finished run to outcome kind=pr, carrying the
// PR URL the tool produced and the run's actual termination reason.
func TestE2EFakePRToolOutcomeIsPR(t *testing.T) {
	logs := captureLogs(t)

	srv := newStubInferenceServer(t,
		stubToolCall("gitea", `{"action":"create-pr","repo":"kit/hirdforge","head":"fix/widget","title":"Fix widget"}`),
		stubContent("Done. Opened the PR: "+fakePRURL),
	)

	tool := &fakeGiteaPRTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(tool)
	deps.Workspace = t.TempDir()

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-outcome-pr", "", "Please create a PR for the widget fix.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	reasons := []string{}
	for _, e := range logs.entries() {
		if e["msg"] == "session_termination" {
			if r, ok := e["reason"].(string); ok {
				reasons = append(reasons, r)
			}
		}
	}
	if len(reasons) == 0 {
		t.Fatal("expected at least one session_termination event")
	}
	oc := ClassifyRunOutcome(out, TerminationReason(reasons[0]))

	if oc.Kind != OutcomePR {
		t.Errorf("outcome kind = %q, want %q (content: %q)", oc.Kind, OutcomePR, out)
	}
	if oc.PRURL != fakePRURL {
		t.Errorf("outcome PRURL = %q, want %q", oc.PRURL, fakePRURL)
	}
	if oc.TerminationReason != TerminationCompleted {
		t.Errorf("outcome TerminationReason = %q, want %q", oc.TerminationReason, TerminationCompleted)
	}
}
