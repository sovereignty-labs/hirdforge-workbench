package main

// Harness Telemetry Scorecard: GET /api/v1/metrics/harness?days=N
//
// Read-only aggregation over the durable store (turns + events tables) for
// the last N days (default 7, clamped 1..90). The handler opens its own
// mode=ro SQLite connection so the scorecard can never contend with (or
// mutate) the server's single writer connection. Every counter degrades to
// zero on an empty DB, a missing table, or an unparsable stamp — the
// scorecard must never fail because a store is young.
//
// Metric derivations (schema: pkg/store/store.go turns/events DDL):
//   - total/finished/abnormal turns: turns.state in the window.
//   - max_rounds_hits: window turns that stopped on the round cap —
//     stop_reason='max_turns_reached', or a durable turn.ended_abnormally
//     event carrying that reason, deduped per turn.
//   - total_tool_calls: durable tool_start rows in the window (one per
//     call); failed_tool_calls: tool_end rows with ok=false, excluding
//     ordinary non-zero shell exits (see isNonZeroShellExit); non_zero_exec_
//     exits: those shell exits counted apart so real tool/schema errors stop
//     drowning in grep-zero-match / failing-test noise;
//     read_before_edit_errors: failures whose result excerpt names the
//     read-before-edit guard.
//   - by_model: per turns.model — turns, tool calls attributed through the
//     session→turn join, and failed tools attributed likewise.
//   - subagent_wakes: subagent.wake_dispatched events; avg_wake_handoff_ms
//     is the mean child-thread last-finished-turn → parent-thread
//     first-started-turn delta across those wakes when both ends resolve,
//     else 0.
//   - prompt/completion_tokens: usage payloads in the durable log summed
//     over the window (0 today; summed when a harness records them).

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	harnessMetricsDefaultDays = 7
	harnessMetricsMinDays     = 1
	harnessMetricsMaxDays     = 90

	// harnessMetricsMaxModels caps the by_model array (most turns first).
	harnessMetricsMaxModels = 10
)

// HarnessModelMetrics is one model's row in the scorecard's by_model table.
type HarnessModelMetrics struct {
	Model            string  `json:"model"`
	Turns            int     `json:"turns"`
	AvgToolsPerTurn  float64 `json:"avg_tools_per_turn"`
	FailedTools      int     `json:"failed_tools"`
	NonZeroExecExits int     `json:"non_zero_exec_exits"`
}

// HarnessMetrics is the GET /api/v1/metrics/harness response body.
type HarnessMetrics struct {
	WindowDays int `json:"window_days"`
	// Turn outcomes.
	TotalTurns int `json:"total_turns"`
	Finished   int `json:"finished_turns"`
	Abnormal   int `json:"abnormal_turns"`
	MaxRounds  int `json:"max_rounds_hits"`
	// Tool activity.
	ToolCalls       int `json:"total_tool_calls"`
	FailedToolCalls int `json:"failed_tool_calls"`
	// NonZeroExecExits counts ok=false tool_end rows that are ordinary
	// non-zero shell exits (exec/host_exec/run_command returning e.g.
	// "exit status 1" from a zero-match grep or a failing test) — they are
	// deliberately excluded from FailedToolCalls.
	NonZeroExecExits int `json:"non_zero_exec_exits"`
	ReadBeforeEdit   int `json:"read_before_edit_errors"`
	// Subagent wake telemetry.
	Wakes          int   `json:"subagent_wakes"`
	AvgWakeHandoff int64 `json:"avg_wake_handoff_ms"`
	// Token accounting (0 until a harness records usage).
	PromptTokens     int64                 `json:"prompt_tokens"`
	CompletionTokens int64                 `json:"completion_tokens"`
	ByModel          []HarnessModelMetrics `json:"by_model"`
}

type toolEndOutcome uint8

const (
	toolEndSuccess toolEndOutcome = iota
	toolEndNonZeroExit
	toolEndFailed
)

type toolEndPayload struct {
	CallID   string `json:"call_id"`
	Tool     string `json:"tool"`
	OK       bool   `json:"ok"`
	Excerpt  string `json:"result_excerpt"`
	Error    string `json:"error"`
	ExitCode *int   `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
}

var (
	strictErrorExitRe      = regexp.MustCompile(`^(?:process\s+)?exit(?:ed\s+with)?\s+(?:status|code)\s+(-?\d+)$`)
	nativeFooterExitRe     = regexp.MustCompile(`\[exit:(-?\d+)\s*\|`)
	phraseExitRe           = regexp.MustCompile(`(?i)\b(?:process\s+)?exit(?:ed\s+with)?\s+(?:status|code)\s+(-?\d+)\b`)
	blockingDiagWordRe     = regexp.MustCompile(`(?i)\b(?:timeout|policy|approval|denied|blocked|required|refused)\b`)
	hostExecJSONExitCodeRe = regexp.MustCompile(`"exitCode"\s*:\s*(-?\d+)`)
	hostExecJSONTimedOutRe = regexp.MustCompile(`"timedOut"\s*:\s*(true|false)`)
)

func isHostExecTool(tool string) bool {
	return strings.EqualFold(strings.TrimSpace(tool), "host_exec")
}

func isShellExecTool(tool string) bool {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "exec", "host_exec", "run_command":
		return true
	default:
		return false
	}
}

func isValidNonZeroExitCode(code int) bool {
	return code >= 1 && code <= 255 && code != 124
}

func hasBlockingDiagnostic(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	for _, bad := range []string{
		"timed out", "deadline exceeded", "command stopped",
		"spawn failed", "fork/exec", "executable file not found",
		"no such file or directory", "read-before-edit",
		"permission denied", "invalid argument", "invalid parameter",
		"invalid cwd", "schema validation",
	} {
		if strings.Contains(lower, bad) {
			return true
		}
	}
	return blockingDiagWordRe.MatchString(s)
}

func extractLastExitCode(re *regexp.Regexp, s string) (int, bool) {
	matches := re.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(matches[len(matches)-1][1])
	if err != nil {
		return 0, false
	}
	return n, true
}

func findUnescapedJSONToken(raw string, re *regexp.Regexp) (string, bool) {
	for _, loc := range re.FindAllStringSubmatchIndex(raw, -1) {
		start := loc[0]
		bs := 0
		for i := start - 1; i >= 0 && raw[i] == '\\'; i-- {
			bs++
		}
		if bs%2 == 1 {
			continue
		}
		// Require JSON structural boundary before the key quote so arbitrary
		// stdout never masquerades as a JSON key.
		prevOK := start == 0
		for i := start - 1; i >= 0; i-- {
			c := raw[i]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
				continue
			}
			prevOK = c == '{' || c == ','
			break
		}
		if prevOK {
			return raw[loc[2]:loc[3]], true
		}
	}
	return "", false
}

// parseHostExecMeta extracts exitCode and timedOut from host_exec's JSON
// output (either full JSON pre-truncation or a truncated historical excerpt).
func parseHostExecMeta(raw string) (exitCode *int, timedOut bool, hasTimedOut bool, parsed bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return nil, false, false, false
	}
	var doc struct {
		ExitCode *int  `json:"exitCode"`
		TimedOut *bool `json:"timedOut"`
	}
	if json.Unmarshal([]byte(trimmed), &doc) == nil && (doc.ExitCode != nil || doc.TimedOut != nil) {
		if doc.TimedOut != nil {
			timedOut = *doc.TimedOut
			hasTimedOut = true
		}
		return doc.ExitCode, timedOut, hasTimedOut, true
	}
	if tok, ok := findUnescapedJSONToken(trimmed, hostExecJSONExitCodeRe); ok {
		if n, err := strconv.Atoi(tok); err == nil {
			exitCode = &n
			parsed = true
		}
	}
	if tok, ok := findUnescapedJSONToken(trimmed, hostExecJSONTimedOutRe); ok {
		timedOut = tok == "true"
		hasTimedOut = true
		parsed = true
	}
	return exitCode, timedOut, hasTimedOut, parsed
}

// isNonZeroShellExit classifies a failed tool call excerpt as an ordinary
// non-zero command exit from a shell tool.
func isNonZeroShellExit(tool, excerpt string) bool {
	return isNonZeroShellExitPayload(tool, "", excerpt, nil, false)
}

// isNonZeroShellExitPayload classifies a failed shell tool_end payload as an
// ordinary non-zero command exit (1..255, excluding 124). Explicit error
// metadata takes strict precedence over stdout/excerpt footers.
func isNonZeroShellExitPayload(tool, errText, excerpt string, exitCode *int, timedOut bool) bool {
	if !isShellExecTool(tool) || timedOut {
		return false
	}
	if errTrim := strings.TrimSpace(errText); errTrim != "" {
		m := strictErrorExitRe.FindStringSubmatch(strings.ToLower(errTrim))
		if m == nil {
			return false
		}
		code, err := strconv.Atoi(m[1])
		if err != nil || !isValidNonZeroExitCode(code) {
			return false
		}
		if exitCode != nil && (*exitCode != code || !isValidNonZeroExitCode(*exitCode)) {
			return false
		}
		return true
	}
	if exitCode != nil {
		// Authoritative numeric exit_code (when error/timed_out are absent)
		// takes precedence over stdout excerpt heuristics.
		return isValidNonZeroExitCode(*exitCode)
	}
	if hasBlockingDiagnostic(excerpt) {
		return false
	}
	if code, ok := extractLastExitCode(nativeFooterExitRe, excerpt); ok {
		return isValidNonZeroExitCode(code)
	}
	if code, ok := extractLastExitCode(phraseExitRe, excerpt); ok {
		return isValidNonZeroExitCode(code)
	}
	return false
}

func classifyToolEnd(p toolEndPayload) toolEndOutcome {
	if p.OK && p.Error == "" {
		if p.TimedOut {
			return toolEndFailed
		}
		if !isHostExecTool(p.Tool) {
			return toolEndSuccess
		}
		if p.ExitCode != nil {
			if *p.ExitCode == 0 {
				return toolEndSuccess
			}
			if *p.ExitCode > 0 && *p.ExitCode <= 255 {
				return toolEndNonZeroExit
			}
			return toolEndFailed
		}
		ec, to, hasTO, parsed := parseHostExecMeta(p.Excerpt)
		if !parsed {
			return toolEndSuccess
		}
		if to {
			return toolEndFailed
		}
		if ec == nil || *ec == 0 {
			return toolEndSuccess
		}
		if *ec > 0 && *ec <= 255 && !(*ec == 124 && !hasTO) {
			return toolEndNonZeroExit
		}
		return toolEndFailed
	}
	if isNonZeroShellExitPayload(p.Tool, p.Error, p.Excerpt, p.ExitCode, p.TimedOut) {
		return toolEndNonZeroExit
	}
	return toolEndFailed
}

// clampHarnessMetricsDays resolves ?days= into 1..90. Unparseable input
// falls back to the default rather than erroring — the scorecard is a read
// convenience, never a validation surface.
func clampHarnessMetricsDays(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return harnessMetricsDefaultDays
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return harnessMetricsDefaultDays
	}
	if n < harnessMetricsMinDays {
		return harnessMetricsMinDays
	}
	if n > harnessMetricsMaxDays {
		return harnessMetricsMaxDays
	}
	return n
}

// parseHarnessStamp tolerates the store's RFC3339 stamps and UTC-naive
// second-precision variants.
func parseHarnessStamp(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02T15:04:05", s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

// handleHarnessMetrics serves GET /api/v1/metrics/harness?days=N → 200.
// A store fault degrades to zeros, never a 5xx: the panel shows the window
// it can see.
func (s *Server) handleHarnessMetrics(w http.ResponseWriter, r *http.Request) {
	days := clampHarnessMetricsDays(r.URL.Query().Get("days"))
	m, err := s.collectHarnessMetrics(days)
	if err != nil {
		m = HarnessMetrics{WindowDays: days, ByModel: []HarnessModelMetrics{}}
	}
	m.WindowDays = days
	if m.ByModel == nil {
		m.ByModel = []HarnessModelMetrics{}
	}
	writeJSON(w, http.StatusOK, m)
}

// collectHarnessMetrics runs the window aggregation on a private read-only
// connection to this data dir's state.sqlite.
func (s *Server) collectHarnessMetrics(days int) (HarnessMetrics, error) {
	m := HarnessMetrics{WindowDays: days, ByModel: []HarnessModelMetrics{}}
	db, err := s.openHarnessMetricsDB()
	if err != nil {
		return m, err
	}
	defer db.Close()
	cutoff := time.Now().UTC().AddDate(0, 0, -days).UTC().Format(time.RFC3339)

	turns, _, err := readHarnessTurns(db, cutoff)
	if err != nil {
		return m, err
	}
	events, err := readHarnessEvents(db, cutoff)
	if err != nil {
		return m, err
	}
	aggregateHarnessTurns(turns, &m)
	aggregateHarnessEvents(db, events, turns, &m)

	// by_model: sort by turns desc, model asc for a stable order; cap the list.
	models := map[string]*modelHarnessAgg{}
	for _, t := range turns {
		a := models[t.model]
		if a == nil {
			a = &modelHarnessAgg{}
			models[t.model] = a
		}
		a.turns++
		a.tools += t.toolStarts
		a.failed += t.toolFails
		a.nonZeroExits += t.nonZeroExits
	}
	for model, a := range models {
		avg := 0.0
		if a.turns > 0 {
			avg = float64(a.tools) / float64(a.turns)
		}
		m.ByModel = append(m.ByModel, HarnessModelMetrics{
			Model:            model,
			Turns:            a.turns,
			AvgToolsPerTurn:  roundHarness2(avg),
			FailedTools:      a.failed,
			NonZeroExecExits: a.nonZeroExits,
		})
	}
	sort.Slice(m.ByModel, func(i, j int) bool {
		if m.ByModel[i].Turns != m.ByModel[j].Turns {
			return m.ByModel[i].Turns > m.ByModel[j].Turns
		}
		return m.ByModel[i].Model < m.ByModel[j].Model
	})
	if len(m.ByModel) > harnessMetricsMaxModels {
		m.ByModel = m.ByModel[:harnessMetricsMaxModels]
	}
	return m, nil
}

type modelHarnessAgg struct {
	turns        int
	tools        int
	failed       int
	nonZeroExits int
}

func roundHarness2(f float64) float64 {
	return float64(int64(f*100+0.5)) / 100
}

// openHarnessMetricsDB opens a private read-only connection to the store
// file, so a probe surfaces the read-only open failure here rather than on
// the first real query.
func (s *Server) openHarnessMetricsDB() (*sql.DB, error) {
	path := s.harnessStorePath()
	if path == "" {
		return nil, fmt.Errorf("no store file")
	}
	dsn := "file:" + path + "?mode=ro&_pragma=busy_timeout(2000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM turns LIMIT 1`).Scan(&n); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// harnessStorePath is the server's state.sqlite path ("" when it has none).
func (s *Server) harnessStorePath() string {
	if s == nil || s.dataDir == "" {
		return ""
	}
	p := filepath.Join(s.dataDir, "state.sqlite")
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// harnessTurn is the per-turn row the aggregation consumes.
type harnessTurn struct {
	id           string
	sessionID    string
	model        string
	state        string
	startedAt    time.Time
	finishedAt   time.Time
	haveFinish   bool
	stopReason   string
	toolStarts   int
	toolFails    int
	nonZeroExits int
	capped       bool
}

// readHarnessTurns returns the window's turns and the session→model map.
func readHarnessTurns(db *sql.DB, cutoff string) ([]harnessTurn, map[string]string, error) {
	rows, err := db.Query(`SELECT id, session_id, model, state, started_at, finished_at, stop_reason FROM turns WHERE started_at >= ?`, cutoff)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var turns []harnessTurn
	sessionModel := map[string]string{}
	for rows.Next() {
		var t harnessTurn
		var started string
		var finished, stop sql.NullString
		var session sql.NullString
		if err := rows.Scan(&t.id, &session, &t.model, &t.state, &started, &finished, &stop); err != nil {
			continue
		}
		if t.model == "" {
			t.model = "(unknown)"
		}
		if ts, ok := parseHarnessStamp(started); ok {
			t.startedAt = ts
		}
		if session.Valid && session.String != "" {
			t.sessionID = session.String
			sessionModel[session.String] = t.model
		}
		if finished.Valid {
			if ts, ok := parseHarnessStamp(finished.String); ok {
				t.finishedAt = ts
				t.haveFinish = true
			}
		}
		if stop.Valid {
			t.stopReason = strings.TrimSpace(stop.String)
		}
		turns = append(turns, t)
	}
	return turns, sessionModel, rows.Err()
}

// aggregateHarnessTurns folds the turn rows into the scorecard counters.
func aggregateHarnessTurns(turns []harnessTurn, m *HarnessMetrics) {
	for i := range turns {
		t := &turns[i]
		m.TotalTurns++
		switch t.state {
		case "finished":
			m.Finished++
		case "error", "stopped":
			m.Abnormal++
		}
		if t.stopReason == "max_turns_reached" {
			t.capped = true
		}
	}
	m.MaxRounds = countHarnessCapped(turns)
}

func countHarnessCapped(turns []harnessTurn) int {
	n := 0
	for _, t := range turns {
		if t.capped {
			n++
		}
	}
	return n
}

// harnessEvent is one durable event row in the window.
type harnessEvent struct {
	kind      string
	threadID  string
	sessionID string
	ts        time.Time
	payload   []byte
}

// readHarnessEvents returns the window's durable event rows.
func readHarnessEvents(db *sql.DB, cutoff string) ([]harnessEvent, error) {
	rows, err := db.Query(`SELECT kind, thread_id, session_id, ts, payload_json FROM events WHERE ts >= ? ORDER BY id`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []harnessEvent
	for rows.Next() {
		var e harnessEvent
		var thread, session sql.NullString
		var ts string
		var payload []byte
		if err := rows.Scan(&e.kind, &thread, &session, &ts, &payload); err != nil {
			continue
		}
		if thread.Valid {
			e.threadID = thread.String
		}
		if session.Valid {
			e.sessionID = session.String
		}
		if t, ok := parseHarnessStamp(ts); ok {
			e.ts = t
		}
		e.payload = payload
		out = append(out, e)
	}
	return out, rows.Err()
}

// harnessUsage is the token accounting shape the scorecard sums when a
// harness records usage payloads in the durable log.
type harnessUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
}

// aggregateHarnessEvents folds the event rows into the scorecard counters.
func aggregateHarnessEvents(db *sql.DB, events []harnessEvent, turns []harnessTurn, m *HarnessMetrics) {
	bySession := map[string]*harnessTurn{}
	for i := range turns {
		if turns[i].sessionID != "" {
			bySession[turns[i].sessionID] = &turns[i]
		}
	}

	var wakes []harnessEvent
	for _, e := range events {
		switch e.kind {
		case "tool_start":
			m.ToolCalls++
			if t, ok := bySession[e.sessionID]; ok {
				t.toolStarts++
			}
		case "tool_end":
			var p toolEndPayload
			if json.Unmarshal(e.payload, &p) != nil {
				continue
			}
			switch classifyToolEnd(p) {
			case toolEndSuccess:
				continue
			case toolEndNonZeroExit:
				// An ordinary non-zero command exit: counted on its own
				// line, never as a failed tool (per-model too when the
				// session→turn join attributes it).
				m.NonZeroExecExits++
				if t, ok := bySession[e.sessionID]; ok {
					t.nonZeroExits++
				}
			case toolEndFailed:
				m.FailedToolCalls++
				if strings.Contains(p.Error, "read-before-edit") || strings.Contains(p.Excerpt, "read-before-edit") {
					m.ReadBeforeEdit++
				}
				if t, ok := bySession[e.sessionID]; ok {
					t.toolFails++
				}
			}
		case "turn.ended_abnormally":
			var p struct {
				Reason string `json:"reason"`
			}
			if json.Unmarshal(e.payload, &p) != nil {
				continue
			}
			if strings.TrimSpace(p.Reason) == "max_turns_reached" {
				// Dedupe per turn: the stop_reason pass may already have
				// counted this turn.
				if t, ok := bySession[e.sessionID]; ok && !t.capped {
					t.capped = true
					m.MaxRounds++
				}
			}
		case "subagent.wake_dispatched":
			wakes = append(wakes, e)
		}
		// Token usage: only payloads that look like usage are parsed.
		if u, ok := decodeHarnessUsage(e.payload); ok {
			m.PromptTokens += u.PromptTokens + u.InputTokens
			m.CompletionTokens += u.CompletionTokens + u.OutputTokens
		}
	}
	m.Wakes = len(wakes)
	if len(wakes) > 0 && db != nil {
		m.AvgWakeHandoff = harnessAvgWakeHandoffMS(db, wakes)
	}
}

// harnessAvgWakeHandoffMS computes the mean handoff latency across the wake
// dispatch events: the child thread's last finished turn at or before the
// dispatch stamp, against the parent thread's first started turn at or after
// it. The parent resolves from the event payload (parent_thread); returns 0
// when no pair resolves.
func harnessAvgWakeHandoffMS(db *sql.DB, wakes []harnessEvent) int64 {
	var total int64
	var n int
	for _, e := range wakes {
		if e.ts.IsZero() || e.threadID == "" {
			continue
		}
		parentID := harnessWakeParent(e)
		if parentID == "" {
			continue
		}
		childDone, err := lastTurnFinishedAtOrBefore(db, e.threadID, e.ts)
		if err != nil {
			continue
		}
		parentStart, err := firstTurnStartedAtOrAfter(db, parentID, e.ts)
		if err != nil {
			continue
		}
		d := parentStart.Sub(childDone)
		if d < 0 {
			continue // clocks or ordering say this is not a handoff
		}
		total += int64(d.Milliseconds())
		n++
	}
	if n == 0 {
		return 0
	}
	return total / int64(n)
}

// harnessWakeParent resolves the parent thread of one wake dispatch event.
func harnessWakeParent(e harnessEvent) string {
	var p struct {
		ParentThread string `json:"parent_thread"`
	}
	if json.Unmarshal(e.payload, &p) == nil && strings.TrimSpace(p.ParentThread) != "" {
		return strings.TrimSpace(p.ParentThread)
	}
	return ""
}

func lastTurnFinishedAtOrBefore(db *sql.DB, threadID string, t time.Time) (time.Time, error) {
	var s string
	err := db.QueryRow(`SELECT finished_at FROM turns WHERE thread_id=? AND finished_at IS NOT NULL AND finished_at <= ? ORDER BY finished_at DESC LIMIT 1`,
		threadID, t.Format(time.RFC3339)).Scan(&s)
	if err != nil {
		return time.Time{}, err
	}
	ts, ok := parseHarnessStamp(s)
	if !ok {
		return time.Time{}, nil
	}
	return ts, nil
}

func firstTurnStartedAtOrAfter(db *sql.DB, threadID string, t time.Time) (time.Time, error) {
	var s string
	err := db.QueryRow(`SELECT started_at FROM turns WHERE thread_id=? AND started_at >= ? ORDER BY started_at ASC LIMIT 1`,
		threadID, t.Format(time.RFC3339)).Scan(&s)
	if err != nil {
		return time.Time{}, err
	}
	ts, ok := parseHarnessStamp(s)
	if !ok {
		return time.Time{}, nil
	}
	return ts, nil
}

func decodeHarnessUsage(payload []byte) (harnessUsage, bool) {
	if len(payload) == 0 || !strings.Contains(string(payload), "tokens") {
		return harnessUsage{}, false
	}
	var u harnessUsage
	if json.Unmarshal(payload, &u) != nil {
		return harnessUsage{}, false
	}
	if u.PromptTokens+u.CompletionTokens+u.InputTokens+u.OutputTokens <= 0 {
		return harnessUsage{}, false
	}
	return u, true
}
