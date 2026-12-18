package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// stamp formats t the way the scorecard's window predicates compare: RFC3339
// UTC, second precision, so lexicographic string comparison matches chronology.
func stamp(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

// seedHarnessDB inserts raw turns/events rows into the test server's store
// file. The DDL is the real schema (pkg/store/store.go); the scorecard must
// read what the store actually wrote.
func seedHarnessDB(t *testing.T, h *testServer, db *sql.DB) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	insertTurn := func(id, thread, session, model, state, start string, finish sql.NullString, stop sql.NullString) {
		if _, err := db.Exec(`INSERT INTO turns (id, thread_id, session_id, endpoint_id, model, access_mode, state, started_at, finished_at, stop_reason) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			id, thread, session, "ep-test", model, "managed", state, start, finish, stop); err != nil {
			t.Fatalf("seed turn %s: %v", id, err)
		}
	}
	insertEvent := func(kind, thread, session, ts, payload string) {
		if _, err := db.Exec(`INSERT INTO events (project_id, thread_id, session_id, ts, kind, payload_json) VALUES (?, ?, ?, ?, ?, ?)`,
			"p-test", thread, session, ts, kind, payload); err != nil {
			t.Fatalf("seed event %s: %v", kind, err)
		}
	}

	// In-window turns.
	insertTurn("t1", "A", "s1", "qwen", "finished", stamp(now.Add(-90*time.Minute)), sql.NullString{String: stamp(now.Add(-89 * time.Minute)), Valid: true}, sql.NullString{})
	insertTurn("t2", "A", "s1", "qwen", "error", stamp(now.Add(-80*time.Minute)), sql.NullString{String: stamp(now.Add(-79 * time.Minute)), Valid: true}, sql.NullString{String: "max_turns_reached", Valid: true})
	insertTurn("t4", "B", "s3", "deepseek", "finished", stamp(now.Add(-50*time.Minute)), sql.NullString{String: stamp(now.Add(-49 * time.Minute)), Valid: true}, sql.NullString{})
	insertTurn("t5", "parent1", "s5", "qwen", "finished", stamp(now.Add(-9*time.Minute)), sql.NullString{String: stamp(now.Add(-8 * time.Minute)), Valid: true}, sql.NullString{})
	insertTurn("t6", "child1", "s6", "qwen", "finished", stamp(now.Add(-12*time.Minute)), sql.NullString{String: stamp(now.Add(-11 * time.Minute)), Valid: true}, sql.NullString{})
	// Out-of-window (10 days back): excluded at days=7, and again at days=1.
	insertTurn("t3", "A", "s2", "deepseek", "finished", stamp(now.Add(-240*time.Hour)), sql.NullString{String: stamp(now.Add(-239 * time.Hour)), Valid: true}, sql.NullString{})

	// Tool activity: 3 in-window starts (one 3 days back, still in the 7d
	// window but not the 1d window), one read-before-edit failure.
	insertEvent("tool_start", "A", "s1", stamp(now.Add(-70*time.Minute)), "")
	insertEvent("tool_start", "A", "s1", stamp(now.Add(-60*time.Minute)), "")
	insertEvent("tool_start", "B", "s3", stamp(now.Add(-72*time.Hour)), "")
	insertEvent("tool_end", "A", "s1", stamp(now.Add(-59*time.Minute)), `{"call_id":"c1","tool":"edit","ok":false,"result_excerpt":"read-before-edit: read the file first"}`)
	insertEvent("tool_end", "A", "s1", stamp(now.Add(-58*time.Minute)), `{"call_id":"c2","tool":"read","ok":true}`)

	// Abnormal-end events: one caps t4 (no stop_reason on the row), one
	// names an unknown session and must not count.
	insertEvent("turn.ended_abnormally", "B", "s3", stamp(now.Add(-45*time.Minute)), `{"reason":"max_turns_reached"}`)
	insertEvent("turn.ended_abnormally", "A", "s-nope", stamp(now.Add(-44*time.Minute)), `{"reason":"max_turns_reached"}`)

	// Wake dispatch: child child1 finished -11m, dispatch -10m, parent
	// parent1's next turn started -9m → handoff 120000ms.
	insertEvent("subagent.wake_dispatched", "child1", "", stamp(now.Add(-10*time.Minute)), `{"parent_thread":"parent1"}`)

	// Token usage payload.
	insertEvent("model_usage", "A", "s1", stamp(now.Add(-30*time.Minute)), `{"prompt_tokens":100,"completion_tokens":50}`)
}

func seedHarnessStore(t *testing.T, h *testServer) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(h.dataDir, "state.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	seedHarnessDB(t, h, db)
	return db
}

// days clamping: default on junk, bounds at 1 and 90.
func TestHarnessMetricsClampDays(t *testing.T) {
	cases := map[string]int{
		"":      7,
		"abc":   7,
		"0":     1,
		"-5":    1,
		"3":     3,
		"90":    90,
		"91":    90,
		"10000": 90,
	}
	for in, want := range cases {
		if got := clampHarnessMetricsDays(in); got != want {
			t.Errorf("clampHarnessMetricsDays(%q) = %d, want %d", in, got, want)
		}
	}
}

// An empty (but real) store serves the window with clean zeros — never a 5xx.
func TestHarnessMetricsEmptyDB(t *testing.T) {
	h := newTestServerWith(t, nil)
	status, body := h.reqJSON(http.MethodGet, "/api/v1/metrics/harness?days=7", nil)
	if status != http.StatusOK {
		t.Fatalf("GET status = %d, body %v", status, body)
	}
	got := decodeHarness(t, body)
	if got.WindowDays != 7 || got.TotalTurns != 0 || got.Finished != 0 || got.Abnormal != 0 ||
		got.MaxRounds != 0 || got.ToolCalls != 0 || got.FailedToolCalls != 0 ||
		got.ReadBeforeEdit != 0 || got.Wakes != 0 || got.AvgWakeHandoff != 0 ||
		got.PromptTokens != 0 || got.CompletionTokens != 0 {
		t.Fatalf("empty store must be all zeros: %+v", got)
	}
	if got.ByModel == nil || len(got.ByModel) != 0 {
		t.Errorf("empty store by_model must be an empty array, got %+v", got.ByModel)
	}
}

// The full scorecard over a populated store: counters, wake handoff latency,
// token sums, and the by_model table sorted by turns desc.
func TestHarnessMetricsPopulated(t *testing.T) {
	h := newTestServerWith(t, nil)
	seedHarnessStore(t, h)

	status, body := h.reqJSON(http.MethodGet, "/api/v1/metrics/harness?days=7", nil)
	if status != http.StatusOK {
		t.Fatalf("GET status = %d, body %v", status, body)
	}
	m := decodeHarness(t, body)

	if m.WindowDays != 7 {
		t.Errorf("window_days = %d, want 7", m.WindowDays)
	}
	if m.TotalTurns != 5 { // t1,t2,t4,t5,t6 — t3 is 10d back
		t.Errorf("total_turns = %d, want 5", m.TotalTurns)
	}
	if m.Finished != 4 {
		t.Errorf("finished_turns = %d, want 4", m.Finished)
	}
	if m.Abnormal != 1 {
		t.Errorf("abnormal_turns = %d, want 1", m.Abnormal)
	}
	if m.MaxRounds != 2 { // t2 via stop_reason, t4 via ended_abnormally
		t.Errorf("max_rounds_hits = %d, want 2", m.MaxRounds)
	}
	if m.ToolCalls != 3 {
		t.Errorf("total_tool_calls = %d, want 3", m.ToolCalls)
	}
	if m.FailedToolCalls != 1 {
		t.Errorf("failed_tool_calls = %d, want 1", m.FailedToolCalls)
	}
	if m.ReadBeforeEdit != 1 {
		t.Errorf("read_before_edit_errors = %d, want 1", m.ReadBeforeEdit)
	}
	if m.Wakes != 1 {
		t.Errorf("subagent_wakes = %d, want 1", m.Wakes)
	}
	if m.AvgWakeHandoff != 120000 { // -11m child finish → -9m parent start
		t.Errorf("avg_wake_handoff_ms = %d, want 120000", m.AvgWakeHandoff)
	}
	if m.PromptTokens != 100 || m.CompletionTokens != 50 {
		t.Errorf("tokens = %d/%d, want 100/50", m.PromptTokens, m.CompletionTokens)
	}
	if len(m.ByModel) != 2 {
		t.Fatalf("by_model must have 2 rows (t3 is out of window), got %+v", m.ByModel)
	}
	if m.ByModel[0].Model != "qwen" || m.ByModel[0].Turns != 4 {
		t.Errorf("first by_model row = %+v, want qwen with 4 turns", m.ByModel[0])
	}
	if m.ByModel[0].FailedTools != 1 {
		t.Errorf("qwen failed_tools = %d, want 1", m.ByModel[0].FailedTools)
	}
	if m.ByModel[0].AvgToolsPerTurn != 0.5 { // 2 attributed tool_starts / 4 turns
		t.Errorf("qwen avg_tools_per_turn = %v, want 0.5", m.ByModel[0].AvgToolsPerTurn)
	}
	if m.ByModel[1].Model != "deepseek" || m.ByModel[1].Turns != 1 {
		t.Errorf("second by_model row = %+v, want deepseek with 1 turn", m.ByModel[1])
	}
}

// The ?days= window is real: a 3-day-old tool_start counts at days=7 but not
// days=1, and out-of-range values clamp into window_days.
func TestHarnessMetricsWindowClamping(t *testing.T) {
	h := newTestServerWith(t, nil)
	seedHarnessStore(t, h)

	_, wide := h.reqJSON(http.MethodGet, "/api/v1/metrics/harness?days=7", nil)
	if decodeHarness(t, wide).ToolCalls != 3 {
		t.Errorf("days=7 tool_calls = %v, want 3", wide["total_tool_calls"])
	}
	_, narrow := h.reqJSON(http.MethodGet, "/api/v1/metrics/harness?days=1", nil)
	if decodeHarness(t, narrow).ToolCalls != 2 {
		t.Errorf("days=1 tool_calls = %v, want 2", narrow["total_tool_calls"])
	}
	if decodeHarness(t, narrow).WindowDays != 1 {
		t.Errorf("days=1 window_days = %v", narrow["window_days"])
	}
	_, huge := h.reqJSON(http.MethodGet, "/api/v1/metrics/harness?days=5000", nil)
	if decodeHarness(t, huge).WindowDays != 90 {
		t.Errorf("days=5000 must clamp to 90, got %v", huge["window_days"])
	}
	_, junk := h.reqJSON(http.MethodGet, "/api/v1/metrics/harness?days=banana", nil)
	if decodeHarness(t, junk).WindowDays != 7 {
		t.Errorf("days=banana must fall back to 7, got %v", junk["window_days"])
	}
}

// The abnormal-end dedupe: a turn already capped via stop_reason must not be
// counted twice when the ended_abnormally event lands too.
func TestHarnessMetricsMaxRoundsDedupe(t *testing.T) {
	m := HarnessMetrics{WindowDays: 7}
	turns := []harnessTurn{
		{id: "a", sessionID: "s1", model: "qwen", state: "error", stopReason: "max_turns_reached"},
		{id: "b", sessionID: "s2", model: "qwen", state: "error"},
	}
	aggregateHarnessTurns(turns, &m)
	if m.MaxRounds != 1 {
		t.Fatalf("stop_reason pass: MaxRounds = %d, want 1", m.MaxRounds)
	}
	events := []harnessEvent{
		{kind: "turn.ended_abnormally", sessionID: "s1", payload: []byte(`{"reason":"max_turns_reached"}`)},
		{kind: "turn.ended_abnormally", sessionID: "s2", payload: []byte(`{"reason":"max_turns_reached"}`)},
	}
	aggregateHarnessEvents(nil, events, turns, &m)
	if m.MaxRounds != 2 { // s1 deduped, s2 newly capped
		t.Errorf("after dedupe MaxRounds = %d, want 2", m.MaxRounds)
	}
}

func decodeHarness(t *testing.T, body map[string]any) HarnessMetrics {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	var m HarnessMetrics
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode harness metrics: %v (body %v)", err, body)
	}
	return m
}

// --- Non-zero shell exit splitting ---------------------------------------------

// The classifier: shell tools with an exit-status excerpt are ordinary
// non-zero exits; everything else — timeouts, stopped commands, policy/
// approval errors, argument/schema failures, spawn failures, and every
// non-shell tool — stays a failed tool.
func TestIsNonZeroShellExitClassifier(t *testing.T) {
	yes := []struct{ tool, excerpt string }{
		{"exec", "exit status 1"},
		{"exec", "exit status 2"},
		{" exec ", "exit status 1 [exit:1 | 0.3s | 42 bytes]"},
		{"HOST_EXEC", "exit code 1"},
		{"host_exec", "process exited with status 1"},
		{"run_command", "exited with code 3"},
		{"exec", "grep: no matches [exit:1 | 0.1s | 0 bytes]"},
	}
	no := []struct{ tool, excerpt string }{
		// Timeouts and stopped commands.
		{"exec", "command timed out after 30s (pass timeout_sec up to 600 for longer builds/tests)"},
		{"exec", "context deadline exceeded"},
		{"exec", "command stopped: the turn was stopped while it was running"},
		// Policy / approval / permission.
		{"exec", "blocked by policy: command requires approval"},
		{"exec", "policy denied: rm -rf is not allowed"},
		{"exec", "permission denied"},
		{"host_exec", "approval required"},
		{"exec", "refused: destructive command"},
		// Argument / schema / missing-parameter errors.
		{"exec", "command is required"},
		{"host_exec", "timeoutMs must be positive"},
		{"exec", "invalid cwd \"/nope\": stat: no such file or directory"},
		{"exec", "missing required parameter: path"},
		{"run_command", "schema validation failed"},
		// Spawn / exec-start failures.
		{"exec", "exec: \"nosuchbin\": executable file not found in $PATH"},
		{"host_exec", "start host_exec: fork/exec /bin/sh: permission denied"},
		{"exec", "no such file or directory"},
		// Non-shell tools: any failure text stays a failed tool, even when
		// it happens to mention an exit status.
		{"edit", "exit status 1"},
		{"read", "exit status 2"},
		{"write", "read-before-edit: read the file first"},
		{"thread_launch", "policy denied"},
		{"", "exit status 1"},
	}
	for _, c := range yes {
		if !isNonZeroShellExit(c.tool, c.excerpt) {
			t.Errorf("isNonZeroShellExit(%q, %q) = false, want true", c.tool, c.excerpt)
		}
	}
	for _, c := range no {
		if isNonZeroShellExit(c.tool, c.excerpt) {
			t.Errorf("isNonZeroShellExit(%q, %q) = true, want false", c.tool, c.excerpt)
		}
	}
}

// End-to-end aggregation: plain non-zero exits (grep zero-match, failing
// test, linter) land in non_zero_exec_exits overall and per model, never in
// failed_tool_calls; timeouts, stopped commands, policy blocks, and missing
// parameters still count as failed tools; non-shell tools never become
// non-zero exits.
func TestHarnessTelemetryNonZeroExecSplit(t *testing.T) {
	m := HarnessMetrics{WindowDays: 7}
	turns := []harnessTurn{
		{id: "a", sessionID: "s1", model: "qwen", state: "finished"},
		{id: "b", sessionID: "s2", model: "qwen", state: "finished"},
		{id: "c", sessionID: "s3", model: "deepseek", state: "finished"},
	}
	events := []harnessEvent{}
	mk := func(session, tool, excerpt string) harnessEvent {
		return harnessEvent{
			kind:      "tool_end",
			sessionID: session,
			payload:   []byte(`{"call_id":"c","tool":"` + tool + `","ok":false,"result_excerpt":"` + excerpt + `"}`),
		}
	}
	events = append(events,
		// Ordinary non-zero exits → non_zero_exec_exits.
		mk("s1", "exec", "grep: no matches [exit:1 | 0.1s | 0 bytes]"),
		mk("s1", "exec", "exit status 2"),
		mk("s2", "host_exec", "exit code 1"),
		mk("s3", "run_command", "exited with status 3"),
		// Real failures → failed_tool_calls.
		mk("s2", "exec", "command timed out after 30s (pass timeout_sec up to 600 for longer builds/tests)"),
		mk("s2", "exec", "command stopped: the turn was stopped while it was running"),
		mk("s3", "exec", "blocked by policy: rm -rf is not allowed"),
		mk("s3", "exec", "command is required"),
		mk("s1", "edit", "exit status 1"),
		mk("s2", "read", "read-before-edit: read the file first"),
	)

	aggregateHarnessEvents(nil, events, turns, &m)

	if m.NonZeroExecExits != 4 {
		t.Errorf("non_zero_exec_exits = %d, want 4", m.NonZeroExecExits)
	}
	if m.FailedToolCalls != 6 {
		t.Errorf("failed_tool_calls = %d, want 6", m.FailedToolCalls)
	}
	if m.ReadBeforeEdit != 1 {
		t.Errorf("read_before_edit_errors = %d, want 1", m.ReadBeforeEdit)
	}
	if turns[0].nonZeroExits != 2 || turns[0].toolFails != 1 {
		t.Errorf("qwen s1: nonZeroExits=%d toolFails=%d, want 2/1", turns[0].nonZeroExits, turns[0].toolFails)
	}
	if turns[1].nonZeroExits != 1 || turns[1].toolFails != 3 {
		t.Errorf("qwen s2: nonZeroExits=%d toolFails=%d, want 1/3", turns[1].nonZeroExits, turns[1].toolFails)
	}
	if turns[2].nonZeroExits != 1 || turns[2].toolFails != 2 {
		t.Errorf("deepseek s3: nonZeroExits=%d toolFails=%d, want 1/2", turns[2].nonZeroExits, turns[2].toolFails)
	}
}

// The split survives the session→turn join into the by_model table.
func TestHarnessTelemetryNonZeroExecByModel(t *testing.T) {
	h := newTestServerWith(t, nil)
	db, err := sql.Open("sqlite", filepath.Join(h.dataDir, "state.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := db.Exec(`INSERT INTO turns (id, thread_id, session_id, endpoint_id, model, access_mode, state, started_at, finished_at, stop_reason) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		"t1", "A", "s1", "ep-test", "qwen", "managed", "finished", stamp(now.Add(-time.Hour)), sql.NullString{Valid: true}, sql.NullString{}); err != nil {
		t.Fatalf("seed turn: %v", err)
	}
	insert := func(payload string) {
		if _, err := db.Exec(`INSERT INTO events (project_id, thread_id, session_id, ts, kind, payload_json) VALUES (?, ?, ?, ?, ?, ?)`,
			"p-test", "A", "s1", stamp(now.Add(-59*time.Minute)), "tool_end", payload); err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}
	insert(`{"call_id":"c1","tool":"exec","ok":false,"result_excerpt":"grep: no matches [exit:1 | 0.1s | 0 bytes]"}`)
	insert(`{"call_id":"c2","tool":"exec","ok":false,"result_excerpt":"command timed out after 30s"}`)
	insert(`{"call_id":"c3","tool":"edit","ok":false,"result_excerpt":"exit status 1"}`)
	db.Close()

	status, body := h.reqJSON(http.MethodGet, "/api/v1/metrics/harness?days=7", nil)
	if status != http.StatusOK {
		t.Fatalf("GET status = %d, body %v", status, body)
	}
	m := decodeHarness(t, body)
	if m.NonZeroExecExits != 1 {
		t.Errorf("non_zero_exec_exits = %d, want 1", m.NonZeroExecExits)
	}
	if m.FailedToolCalls != 2 {
		t.Errorf("failed_tool_calls = %d, want 2 (timeout + edit)", m.FailedToolCalls)
	}
	if len(m.ByModel) != 1 {
		t.Fatalf("by_model must have 1 row, got %+v", m.ByModel)
	}
	if m.ByModel[0].NonZeroExecExits != 1 || m.ByModel[0].FailedTools != 2 {
		t.Errorf("qwen row = %+v, want non_zero_exec_exits=1 failed_tools=2", m.ByModel[0])
	}
}

// Astra Finding 3 table cases + explicit error precedence over stdout footers.
func TestIsNonZeroShellExitStrictParsingAndErrorPrecedence(t *testing.T) {
	cases := []struct {
		name     string
		tool     string
		errText  string
		excerpt  string
		exitCode *int
		timedOut bool
		want     bool
	}{
		// All 6 table cases from Finding 3 (as excerpt).
		{name: "excerpt exit status 0", tool: "exec", excerpt: "exit status 0", want: false},
		{name: "excerpt exit code unknown", tool: "exec", excerpt: "exit code unknown", want: false},
		{name: "excerpt timeout prefix", tool: "exec", excerpt: "timeout: exit status 1", want: false},
		{name: "excerpt spawn failed prefix", tool: "exec", excerpt: "spawn failed: exit status 1", want: false},
		{name: "excerpt read-before-edit prefix", tool: "exec", excerpt: "read-before-edit: exit status 1", want: false},
		{name: "excerpt FAIL TestInvalidInput", tool: "exec", excerpt: "FAIL TestInvalidInput [exit:1 | 0.1s | 42 bytes]", want: true},
		// Same cases via explicit error field.
		{name: "error exit status 0", tool: "exec", errText: "exit status 0", want: false},
		{name: "error exit code unknown", tool: "exec", errText: "exit code unknown", want: false},
		{name: "error timeout prefix", tool: "exec", errText: "timeout: exit status 1", want: false},
		{name: "error spawn failed prefix", tool: "exec", errText: "spawn failed: exit status 1", want: false},
		{name: "error read-before-edit prefix", tool: "exec", errText: "read-before-edit: exit status 1", want: false},
		{name: "error exit status 1 with TestInvalidInput stdout", tool: "exec", errText: "exit status 1", excerpt: "FAIL TestInvalidInput [exit:1 | 0.1s | 42 bytes]", want: true},
		// Strict precedence: explicit error overrides [exit:1] footer.
		{name: "error fork/exec overrides footer", tool: "exec", errText: "fork/exec /bin/nope: no such file or directory", excerpt: "[exit:1 | 0.0s | 0 bytes]", want: false},
		{name: "error timeout overrides footer", tool: "exec", errText: "command timed out after 30s", excerpt: "[exit:1 | 30.0s | 0 bytes]", want: false},
		{name: "error stopped overrides footer", tool: "exec", errText: "command stopped: the turn was stopped", excerpt: "[exit:-1 | 1.0s | 0 bytes]", want: false},
		// Bounded exit code limits (1..255 excluding 124).
		{name: "footer exit 124", tool: "exec", excerpt: "timed out\n[exit:124 | 30.0s | 0 bytes]", want: false},
		{name: "footer exit 124 alone", tool: "exec", excerpt: "[exit:124 | 30.0s | 0 bytes]", want: false},
		{name: "footer exit -1", tool: "exec", excerpt: "[exit:-1 | 0.2s | 0 bytes]", want: false},
		{name: "footer exit 256", tool: "exec", excerpt: "[exit:256 | 0.1s | 0 bytes]", want: false},
		{name: "footer exit 255", tool: "exec", excerpt: "panic\n[exit:255 | 0.1s | 5 bytes]", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isNonZeroShellExitPayload(tc.tool, tc.errText, tc.excerpt, tc.exitCode, tc.timedOut)
			if got != tc.want {
				t.Errorf("isNonZeroShellExitPayload(%q, %q, %q) = %v, want %v", tc.tool, tc.errText, tc.excerpt, got, tc.want)
			}
			if tc.errText == "" && tc.exitCode == nil && !tc.timedOut {
				if got2 := isNonZeroShellExit(tc.tool, tc.excerpt); got2 != tc.want {
					t.Errorf("isNonZeroShellExit(%q, %q) = %v, want %v", tc.tool, tc.excerpt, got2, tc.want)
				}
			}
		})
	}
}

// Producer-to-aggregation regression: exercises real events.go mapping (native
// exec & host_exec), Codex stream adapter -> TurnIO -> events.go, ACP
// run_command via TurnIO, and historical truncated host_exec payloads, all
// flowing into aggregateHarnessEvents.
func TestHarnessTelemetryProducerToAggregation(t *testing.T) {
	var captured []harnessEvent
	captureDurable := func(sessionID string) func(string, any) {
		return func(kind string, payload any) {
			b, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("marshal %s: %v", kind, err)
			}
			captured = append(captured, harnessEvent{
				kind:      kind,
				sessionID: sessionID,
				payload:   b,
			})
		}
	}

	// 1. Native mapper (events.go): native exec + host_exec ToolResult payloads.
	sesNative := Session{ID: "s-native", ThreadID: "th1"}
	nativeMapper := newSessionMapper(newEventBus(), sesNative, time.Now(), nil, captureDurable(sesNative.ID))
	emitNative := func(tool string, res toolpkg.ToolResult) {
		nativeMapper.sink(agent.Event{Kind: agent.EventToolStart, Tool: tool, Args: map[string]any{"command": "cmd"}})
		nativeMapper.sink(agent.Event{Kind: agent.EventToolEnd, Tool: tool, Result: res})
	}

	// Native exec: ordinary non-zero exit (even with "InvalidInput" in stdout).
	emitNative("exec", toolpkg.ToolResult{
		Output: "FAIL TestInvalidInput\n[exit:1 | 0.1s | 42 bytes]",
		Error:  "exit status 1",
	})
	// Native exec: timeout (Error must beat stdout footer).
	emitNative("exec", toolpkg.ToolResult{
		Output: "running...\n[exit:124 | 30.0s | 10 bytes]",
		Error:  "command timed out after 30s (pass timeout_sec up to 600 for longer builds/tests)",
	})
	// Native exec: cancellation.
	emitNative("exec", toolpkg.ToolResult{
		Output: "partial\n[exit:-1 | 1.0s | 7 bytes]",
		Error:  "command stopped: the turn was stopped while it was running",
	})
	// Native exec: spawn failure (footer says [exit:1], Error has fork/exec).
	emitNative("exec", toolpkg.ToolResult{
		Output: "[exit:1 | 0.0s | 0 bytes]",
		Error:  "fork/exec /nonexistent/bin: no such file or directory",
	})

	// host_exec JSON payloads (all have Error == "", i.e. ok: true).
	bigStdout := strings.Repeat("line of output\n", 200) // > 2KB: truncates result_excerpt past timedOut
	hostJSON := func(exitCode int, timedOut bool, stdout string) string {
		b, err := json.MarshalIndent(map[string]any{
			"cwd":        "/tmp",
			"durationMs": 50,
			"exitCode":   exitCode,
			"stdout":     stdout,
			"stderr":     "",
			"timedOut":   timedOut,
		}, "", "  ")
		if err != nil {
			t.Fatalf("marshal host_exec json: %v", err)
		}
		return string(b)
	}
	// host_exec exitCode=1, timedOut=false -> non_zero_exec_exits.
	emitNative("host_exec", toolpkg.ToolResult{Output: hostJSON(1, false, "no match")})
	// host_exec exitCode=124, timedOut=true with huge stdout so result_excerpt
	// truncates away "timedOut": true -> events.go must still capture timed_out=true -> failed_tool_calls.
	emitNative("host_exec", toolpkg.ToolResult{Output: hostJSON(124, true, bigStdout)})
	// host_exec exitCode=0, timedOut=false -> ordinary success (counted in neither).
	emitNative("host_exec", toolpkg.ToolResult{Output: hostJSON(0, false, "ok")})

	// 2. Codex adapter path (harness_codex.go -> TurnIO -> events.go).
	sesCodex := Session{ID: "s-codex", ThreadID: "th2"}
	codexMapper := newSessionMapper(newEventBus(), sesCodex, time.Now(), nil, captureDurable(sesCodex.ID))
	codexIO := &sessionTurnIO{ses: sesCodex, mapper: codexMapper}
	parseCodex := newCodexStreamParser(codexIO)
	codexLines := []string{
		`{"type":"item.started","item":{"id":"cx1","type":"command_execution","command":"grep missing file.txt"}}`,
		`{"type":"item.completed","item":{"id":"cx1","type":"command_execution","command":"grep missing file.txt","status":"failed","exit_code":1,"aggregated_output":""}}`,
		`{"type":"item.started","item":{"id":"cx1b","type":"command_execution","command":"go test ./..."}}`,
		`{"type":"item.completed","item":{"id":"cx1b","type":"command_execution","command":"go test ./...","status":"completed","exit_code":1,"aggregated_output":"FAIL policy required timeout"}}`,
		`{"type":"item.started","item":{"id":"cx2","type":"command_execution","command":"git status"}}`,
		`{"type":"item.completed","item":{"id":"cx2","type":"command_execution","command":"git status","status":"completed","exit_code":0,"aggregated_output":"clean"}}`,
		`{"type":"item.started","item":{"id":"cx3","type":"command_execution","command":"sleep 999"}}`,
		`{"type":"item.completed","item":{"id":"cx3","type":"command_execution","command":"sleep 999","status":"failed","exit_code":124,"error":{"message":"command timed out"}}}`,
		`{"type":"item.started","item":{"id":"cx4","type":"command_execution","command":"rm -rf /"}}`,
		`{"type":"item.completed","item":{"id":"cx4","type":"command_execution","command":"rm -rf /","status":"declined"}}`,
	}
	for _, line := range codexLines {
		parseCodex([]byte(line), func(string) {}, func(string) {})
	}

	// 3. ACP run_command via TurnIO.
	sesACP := Session{ID: "s-acp", ThreadID: "th3"}
	acpMapper := newSessionMapper(newEventBus(), sesACP, time.Now(), nil, captureDurable(sesACP.ID))
	acpIO := &sessionTurnIO{ses: sesACP, mapper: acpMapper}
	acpIO.ToolStart(harness.ToolStart{CallID: "acp:1", Tool: "run_command"})
	acpIO.ToolEnd(harness.ToolEnd{
		CallID:        "acp:1",
		Tool:          "run_command",
		OK:            false,
		ResultExcerpt: "Command exited with code 2\nFAIL TestBar",
		Command:       "go test ./...",
	})
	acpIO.ToolStart(harness.ToolStart{CallID: "acp:2", Tool: "run_command"})
	acpIO.ToolEnd(harness.ToolEnd{
		CallID:        "acp:2",
		Tool:          "run_command",
		OK:            false,
		ResultExcerpt: "command timed out after 30s",
		Command:       "sleep 60",
	})

	// 4. Historical truncated host_exec events (no exit_code/timed_out fields).
	captured = append(captured,
		harnessEvent{
			kind:      "tool_end",
			sessionID: sesNative.ID,
			payload:   []byte(`{"call_id":"hist1","tool":"host_exec","ok":true,"result_excerpt":"{\n  \"cwd\": \"/tmp\",\n  \"exitCode\": 2,\n  \"stdout\": \"truncated…"}`),
		},
		harnessEvent{
			kind:      "tool_end",
			sessionID: sesNative.ID,
			payload:   []byte(`{"call_id":"hist2","tool":"host_exec","ok":true,"result_excerpt":"{\n  \"cwd\": \"/tmp\",\n  \"exitCode\": 124,\n  \"stdout\": \"truncated…"}`),
		},
		harnessEvent{
			kind:      "tool_end",
			sessionID: sesNative.ID,
			payload:   []byte(`{"call_id":"hist3","tool":"host_exec","ok":true,"result_excerpt":"{\n  \"cwd\": \"/tmp\",\n  \"exitCode\": 0,\n  \"stdout\": \"\\\"exitCode\\\": 1\",\n  \"timedOut\": false\n}"}`),
		},
	)

	turns := []harnessTurn{
		{id: "t1", sessionID: sesNative.ID, model: "model-native", state: "finished"},
		{id: "t2", sessionID: sesCodex.ID, model: "model-codex", state: "finished"},
		{id: "t3", sessionID: sesACP.ID, model: "model-acp", state: "finished"},
	}
	m := HarnessMetrics{WindowDays: 7}
	aggregateHarnessEvents(nil, captured, turns, &m)

	// Expected totals:
	// - s-native:
	//   non-zero exits: exec(exit 1), host_exec(exit 1), hist1(exit 2) => 3
	//   failed tools:   exec(timeout), exec(stopped), exec(spawn), host_exec(timedOut=true), hist2(124 truncated) => 5
	// - s-codex:
	//   non-zero exits: cx1(exit 1), cx1b(exit 1 with "FAIL policy required timeout" stdout) => 2
	//   failed tools:   cx3(timeout), cx4(declined) => 2
	// - s-acp:
	//   non-zero exits: acp:1(exited with code 2) => 1
	//   failed tools:   acp:2(timeout) => 1
	if m.NonZeroExecExits != 6 {
		t.Errorf("NonZeroExecExits = %d, want 6", m.NonZeroExecExits)
	}
	if m.FailedToolCalls != 8 {
		t.Errorf("FailedToolCalls = %d, want 8", m.FailedToolCalls)
	}
	if turns[0].nonZeroExits != 3 || turns[0].toolFails != 5 {
		t.Errorf("native turn = exits:%d fails:%d, want 3/5", turns[0].nonZeroExits, turns[0].toolFails)
	}
	if turns[1].nonZeroExits != 2 || turns[1].toolFails != 2 {
		t.Errorf("codex turn = exits:%d fails:%d, want 2/2", turns[1].nonZeroExits, turns[1].toolFails)
	}
	if turns[2].nonZeroExits != 1 || turns[2].toolFails != 1 {
		t.Errorf("acp turn = exits:%d fails:%d, want 1/1", turns[2].nonZeroExits, turns[2].toolFails)
	}
}
