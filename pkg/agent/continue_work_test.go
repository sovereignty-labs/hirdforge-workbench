package agent

import "testing"

func TestReplySaysWorkContinues(t *testing.T) {
	cases := []struct {
		content string
		want    bool
	}{
		{"Hard evidence found: Grafana 12.2.1 and distributed log aggregation are live. Now measuring the details that go in FACTS.md rows.", true},
		{"I'll check the pod versions next.", true},
		{"Let me read FACTS.md.", true},
		{"I still need to write the rows.", true},
		{"About to measure the retention window.", true},
		{"Next: compare the chart to the live scrape config.", true},
		{"I reviewed the code but have nothing conclusive to report.", false},
		{"Updated FACTS.md. I'll leave the commit to you.", false},
		{"Let me know if you want the rows changed.", false},
		{"Grafana 12.2.1 and distributed log aggregation are live.", false},
		{"The row is not yet in FACTS.md, so I removed the claim.", false},
		{"", false},
		{"- WHY: Stopped before making any edits.\n- DONE: No files changed.\n- REMAINING:\n- [ ] Add the Grafana row.", true},
		{"I explained why: the scrape was down. The remaining work is yours.", false},
		{"## What's waiting\n\n| Item |", true},
		{"| Item | Status |\n|---|---|\n| Grafana row | open |", false},
		{"```\ncolor: red", true},
		{"The calls waiting on you:", true},
		{"## What's waiting", true},
		{"-", true},
		{"1.", true},
		{"Done. The row is red.", false},
	}
	for _, tc := range cases {
		if got := replySaysWorkContinues(tc.content); got != tc.want {
			t.Errorf("replySaysWorkContinues(%q) = %v, want %v", tc.content, got, tc.want)
		}
	}
}

func TestContinueUnfinishedWorkOnce(t *testing.T) {
	status := "Now measuring the details that go in FACTS.md rows."
	var messages []Message
	if !continueUnfinishedWork("none", true, false, 2, 30, status, "", &messages) {
		t.Fatal("expected one nudge")
	}
	if len(messages) != 2 || messages[1].Content != continueWorkNudge() {
		t.Fatalf("messages = %+v", messages)
	}
	if continueUnfinishedWork("none", true, true, 3, 30, status, "", &messages) {
		t.Fatal("a second status must finish the turn")
	}
	if continueUnfinishedWork("none", false, false, 0, 30, status, "", &messages) {
		t.Fatal("a status before any tool call must finish")
	}
	if continueUnfinishedWork("pr", true, false, 2, 30, status, "", &messages) {
		t.Fatal("the PR completion must not use this nudge")
	}
	if continueUnfinishedWork("none", true, false, 29, 30, status, "", &messages) {
		t.Fatal("the last round must not nudge")
	}
	finished := "I reviewed the code but have nothing conclusive to report."
	if continueUnfinishedWork("none", true, false, 2, 30, finished, "", &messages) {
		t.Fatal("a finished answer must not nudge")
	}
	handoff := "- WHY: Stopped before making any edits.\n- REMAINING:\n- [ ] Add the Grafana row."
	var handoffMessages []Message
	if !continueUnfinishedWork("none", false, false, 1, 30, handoff, "", &handoffMessages) {
		t.Fatal("a handoff report must nudge even before this turn calls a tool")
	}
	if continueUnfinishedWork("none", false, true, 2, 30, handoff, "", &handoffMessages) {
		t.Fatal("a second handoff must finish the turn")
	}
	cut := "## What's waiting\n\n| Item |"
	var cutMessages []Message
	if !continueUnfinishedWork("none", true, false, 4, 30, cut, "", &cutMessages) {
		t.Fatal("a cut-off table must nudge")
	}
	var lengthMessages []Message
	if !continueUnfinishedWork("none", false, false, 1, 30, "The picture is complete.", "length", &lengthMessages) {
		t.Fatal("a length stop must nudge even when the sentence is closed")
	}
	if continueUnfinishedWork("none", true, true, 2, 30, "The picture is complete.", "length", &lengthMessages) {
		t.Fatal("a second length stop must finish the turn")
	}
	if continueUnfinishedWork("none", true, false, 2, 30, "The picture is complete.", "stop", &lengthMessages) {
		t.Fatal("finish_reason stop on a closed sentence must finish the turn")
	}
}
