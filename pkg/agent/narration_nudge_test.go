package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

// realValPrematureStops are the 6 real premature narration-stop replies
// observed in Val Operator's native-harness session (t_354_f1c04591 / cyber2).
var realValPrematureStops = []struct {
	name string
	text string
}{
	{
		name: "val_1_checking_prometheus",
		text: "kws-infra's origin is healthy: alerts for family restoration tests (PR #477), CI modernization (#476), probe fixes #474–478. Checking the Prometheus configuration and CI runner status.",
	},
	{
		name: "val_2_emdash_retesting",
		text: "Errors are the old 06:23 Postgres blip. `nc` doesn't exist so that check was invalid — re-testing Postgres port properly.",
	},
	{
		name: "val_3_one_final_readiness_check",
		text: "Config is live (`720h` at line 24, `retention_enabled: true` at :27), queries flowing. One final readiness check since `/ready` was mid-warmup.",
	},
	{
		name: "val_4_checking_journal",
		text: "STT returns **HTTP 200** now (the empty text is correct for a 440Hz sine tone — no speech). Checking the journal for CUDA/NVML errors post-restart.",
	},
	{
		name: "val_5_inline_checklist_and_proceed",
		text: "No todo tool exists in this session (checking the available toolset — it isn't among them), so I'll carry the checklist inline and proceed: [1] repos ✓ [2] GitOps (re-verify with correct columns) [3] backups/alerts [4] CI runner [5] log aggregation retention live [6] the voice server STT.",
	},
	{
		name: "val_6_retrying_with_sudo",
		text: "`pct` runs as root — sudo wasn't in the script I referenced earlier. Retrying with sudo.",
	},
}

func TestLooksLikePrematureNarrationPositive(t *testing.T) {
	for _, tc := range realValPrematureStops {
		t.Run(tc.name, func(t *testing.T) {
			if !looksLikePrematureNarration(tc.text) {
				t.Errorf("expected premature narration match for real Val stop %q", tc.text)
			}
		})
	}

	extraPositives := []string{
		"Let me check the Prometheus targets now.",
		"Now I'll inspect the journal logs.",
		"Running `kubectl get pods -A`.",
		"Going to check the CI runner logs.",
		"Trying again with the updated flags.",
		"Verifying log aggregation retention settings.",
		"**Checking** the journal for CUDA errors.",
		"`Retrying` with sudo.",
		"- Checking CI runner status.",
		"Checking why the probe failed.",
		"Now checking the backup status.",
	}
	for _, text := range extraPositives {
		if !looksLikePrematureNarration(text) {
			t.Errorf("expected premature narration match: %q", text)
		}
	}
}

func TestLooksLikePrematureNarrationNegative(t *testing.T) {
	negatives := []string{
		"",
		"   ",
		// Normal final summaries and round reports.
		"All checks done. Round report: repos healthy, CI green, log aggregation live at 720h.",
		"## Val Operator round report\n- Repos: healthy\n- CI: green\n- log aggregation: 720h",
		"## Summary\nChecking the Prometheus config later is optional.",
		"Round complete. All services are green.",
		"Final summary: log aggregation retention is live at 720h and STT returned HTTP 200.",
		// Operator gates, approval requests, and questions.
		"I need your explicit yes before restarting the voice server-stt.",
		"Gate for you: the voice server-stt needs a service restart.",
		"Should I reboot the voice server?",
		"Want me to check Prometheus next?",
		"Awaiting your approval before running the migration.",
		"Please confirm before I restart the container.",
		// Short conversational answers and past-tense statements.
		"Done — log aggregation is live at 720h.",
		"Yes, that looks good.",
		"I already checked the journal and found zero errors.",
		"Let me know if you want anything else checked.",
		"I'll leave the restart to you.",
		// Gerund-subject completed factual statements.
		"Checking the journal showed zero CUDA errors.",
		"Testing the endpoint returned HTTP 200.",
		"Running `go test` passed.",
		"Retrying with sudo worked.",
		"One final readiness check passed.",
		// Over-length responses are reports, not short progress notes.
		strings.Repeat("a", narrationMaxLen+1) + ". Checking the journal.",
	}
	for _, text := range negatives {
		if looksLikePrematureNarration(text) {
			t.Errorf("unexpected premature narration match: %q", text)
		}
	}
}

func TestContinuePrematureNarrationGuards(t *testing.T) {
	const narration = "Retrying with sudo."

	var msgs []Message
	if continuePrematureNarration(false, false, 0, 1, 10, narration, &msgs) {
		t.Fatal("must not nudge when session has no tools")
	}
	if continuePrematureNarration(true, true, 0, 1, 10, narration, &msgs) {
		t.Fatal("must not stack immediately after another ignored no-tool nudge")
	}
	if continuePrematureNarration(true, false, maxNarrationNudges, 1, 10, narration, &msgs) {
		t.Fatal("must not nudge once maxNarrationNudges is reached")
	}
	if continuePrematureNarration(true, false, 0, 9, 10, narration, &msgs) {
		t.Fatal("must leave the last round alone")
	}
	if !continuePrematureNarration(true, false, 0, 1, 10, narration, &msgs) {
		t.Fatal("expected narration nudge")
	}
	if len(msgs) != 2 || msgs[0].Role != "assistant" || msgs[0].Content != narration || msgs[1].Role != "user" || msgs[1].Content != narrationNudge() {
		t.Fatalf("unexpected appended messages: %+v", msgs)
	}
}

func TestNarrationNudgeRescuesAllRealValMessages(t *testing.T) {
	const finalReport = "## Val Operator round report\nAll checks passed."

	for _, tc := range realValPrematureStops {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			srv := newStubInferenceServer(t,
				stubToolCall("repeat-probe", `{}`),
				stubContent(tc.text),
				stubToolCall("repeat-probe", `{}`),
				stubContent(finalReport),
			)
			probe := &repeatProbeTool{}
			deps := harnessDeps(srv)
			deps.Reg.Register(probe)
			deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
			deps.Workspace = t.TempDir()
			deps.Completion = "none"
			deps.Procedure = "none"
			deps.StreamToolRounds = true
			deps.MaxToolRounds = 8

			proc := NewConversationProcessor(deps)
			out, err := proc(context.Background(), "sess-"+tc.name, "", "run health round", nil, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if atomic.LoadInt64(&probe.calls) != 2 {
				t.Fatalf("probe calls = %d, want 2 (pre-narration + post-nudge)", probe.calls)
			}
			if !logs.hasLogMsg("narration_nudge") {
				t.Fatal("expected narration_nudge structured log")
			}
			if out != finalReport {
				t.Fatalf("final output = %q, want clean final report %q", out, finalReport)
			}
			req, ok := srv.lastRequest()
			if !ok {
				t.Fatal("no inference request captured")
			}
			foundNudge := false
			for _, m := range req.Messages {
				if m.Role == "user" && m.Content == narrationNudge() {
					foundNudge = true
					break
				}
			}
			if !foundNudge {
				t.Fatal("expected narration nudge user message in conversation history")
			}
		})
	}
}

func TestNarrationNudgeQuietOnCompletionsAndGates(t *testing.T) {
	cases := []struct {
		name  string
		reply string
	}{
		{"round_report", "## Val Operator round report\n- Repos: healthy\n- log aggregation: 720h"},
		{"all_checks_done", "All checks done. Round report: everything is healthy."},
		{"approval_gate", "I need your explicit yes before restarting the voice server-stt."},
		{"question", "Should I reboot the voice server?"},
		{"past_tense", "I already checked the journal and found zero errors."},
		{"short_done", "Done — log aggregation is live at 720h."},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			srv := newStubInferenceServer(t,
				stubToolCall("repeat-probe", `{}`),
				stubContent(tc.reply),
			)
			probe := &repeatProbeTool{}
			deps := harnessDeps(srv)
			deps.Reg.Register(probe)
			deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
			deps.Workspace = t.TempDir()
			deps.Completion = "none"
			deps.Procedure = "none"
			deps.StreamToolRounds = true
			deps.MaxToolRounds = 8

			proc := NewConversationProcessor(deps)
			out, err := proc(context.Background(), "sess-neg-"+tc.name, "", "run health round", nil, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if logs.hasLogMsg("narration_nudge") {
				t.Fatalf("must not emit narration_nudge for %q", tc.reply)
			}
			if srv.callCount() != 2 {
				t.Fatalf("inference calls = %d, want 2 (tool + clean stop)", srv.callCount())
			}
			if out != tc.reply {
				t.Fatalf("output = %q, want %q", out, tc.reply)
			}
		})
	}
}

func TestNarrationNudgeBoundedToMaxNudges(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("repeat-probe", `{}`),
		stubContent("Checking the Prometheus configuration and CI runner status."),
		stubContent("Retrying with sudo."),
		stubContent("Checking the journal for CUDA/NVML errors post-restart."),
		stubContent("Should never be reached."),
	)
	probe := &repeatProbeTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.StreamToolRounds = true
	deps.MaxToolRounds = 10

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-narration-cap", "", "check cluster", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	nudges := 0
	for _, rec := range logs.entries() {
		if rec["msg"] == "narration_nudge" {
			nudges++
		}
	}
	if nudges != maxNarrationNudges {
		t.Fatalf("narration_nudge count = %d, want %d", nudges, maxNarrationNudges)
	}
	// 1 tool call + maxNarrationNudges nudged narrations + 1 final accepted stop.
	wantCalls := 1 + maxNarrationNudges + 1
	if srv.callCount() != wantCalls {
		t.Fatalf("inference calls = %d, want %d", srv.callCount(), wantCalls)
	}
	if out != "Checking the journal for CUDA/NVML errors post-restart." {
		t.Fatalf("final output = %q", out)
	}
}

func TestNarrationNudgeTriggersBeforeFirstToolCall(t *testing.T) {
	logs := captureLogs(t)
	const checklist = "No todo tool exists in this session (checking the available toolset — it isn't among them), so I'll carry the checklist inline and proceed: [1] repos ✓ [2] GitOps (re-verify with correct columns) [3] backups/alerts [4] CI runner [5] log aggregation retention live [6] the voice server STT."
	const finalReport = "All checks done. Round report: everything is healthy."

	srv := newStubInferenceServer(t,
		stubContent(checklist),
		stubToolCall("repeat-probe", `{}`),
		stubContent(finalReport),
	)
	probe := &repeatProbeTool{}
	deps := harnessDeps(srv)
	deps.Reg.Register(probe)
	deps.ToolDefs = []ToolDef{{Type: "function", Function: ToolFunctionDef{Name: "repeat-probe"}}}
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.StreamToolRounds = true
	deps.MaxToolRounds = 6

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-narration-round0", "", "start morning round", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if atomic.LoadInt64(&probe.calls) != 1 {
		t.Fatalf("probe calls = %d, want 1", probe.calls)
	}
	if !logs.hasLogMsg("narration_nudge") {
		t.Fatal("expected narration_nudge before first tool call")
	}
	if out != finalReport {
		t.Fatalf("output = %q, want %q", out, finalReport)
	}
}

func TestNarrationNudgeSkippedWithoutTools(t *testing.T) {
	logs := captureLogs(t)
	const narration = "Checking the Prometheus configuration and CI runner status."
	srv := newStubInferenceServer(t, stubContent(narration))
	srv.streamFinal = true
	deps := harnessDeps(srv)
	deps.ToolDefs = nil
	deps.Workspace = t.TempDir()
	deps.Completion = "none"
	deps.Procedure = "none"
	deps.StreamToolRounds = true

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-narration-notools", "", "status?", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if logs.hasLogMsg("narration_nudge") {
		t.Fatal("must not nudge when session has no tools")
	}
	if srv.callCount() != 1 {
		t.Fatalf("inference calls = %d, want 1", srv.callCount())
	}
	if out != narration {
		t.Fatalf("output = %q, want %q", out, narration)
	}
}
