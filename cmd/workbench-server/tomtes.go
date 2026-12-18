// Tomte: standing, named, role-based agents (four-modes, Tomte mode).
//
//   - GET    /api/v1/tomtes
//   - POST   /api/v1/tomtes
//   - GET    /api/v1/tomtes/{id}
//   - PATCH  /api/v1/tomtes/{id}
//   - DELETE /api/v1/tomtes/{id}
//   - POST   /api/v1/tomtes/{id}/pause
//   - POST   /api/v1/tomtes/{id}/wake
//   - POST   /api/v1/tomtes/{id}/run
//   - POST   /api/v1/tomtes/{id}/escalate
//
// A Tomte is a row in the tomtes table plus a backing thread of kind "tomte".
// Everything it does — scheduled rounds, operator-started rounds, chat with
// the operator — runs on that thread, through the same startTurn / policy /
// held-step path as any other thread.
//
// Doctrine (CLAUDE.md, D36.5, D57):
//
//   - Autonomy is a *label over the existing access modes*, never a new
//     privilege tier. ask_first=managed, chores=standard, trusted=unmanaged
//     (tomteAutonomyToAccessMode). Nothing in this file classifies a tool call
//     or relaxes policy.go: a Tomte NEVER bypasses policy.go or the D57
//     workbench-opsd boundary. Even at trusted (unmanaged), host_exec with
//     elevated:true, git push and host.exec.catastrophic stay held/denied
//     exactly as they do for any unmanaged thread — pinned by
//     TestTomteTrustedNeverBypassesPolicy.
//   - The mood is a function of server/store state only (computeTomteMood).
//     No model output sets it, and the model has no tool that can.
//   - Nothing degrades silently: a missing linked schedule, a failed archive
//     step, an unreadable journal source is an event, not a shrug.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// Mood is the server-computed state the UI draws. "needs_you" is the wire
// spelling; the client maps it onto its own "needs".
const (
	tomteMoodAsleep   = "asleep"
	tomteMoodWorking  = "working"
	tomteMoodDone     = "done"
	tomteMoodNeedsYou = "needs_you"
	tomteMoodUnwell   = "unwell"
)

const (
	tomteNameMax       = 80
	tomteRoleMax       = 120
	tomteLoopPresetMax = 64
	tomteVoiceMax      = 64
	// tomteSoulStoreMax bounds what may be stored; tomtePromptPrefixSoulMax
	// bounds what is injected into a turn.
	tomteSoulStoreMax        = 64 * 1024
	tomtePromptPrefixSoulMax = 16 * 1024
	tomteJournalCap          = 50
	tomteRequestMax          = 1 << 20
	tomteStopWait            = 5 * time.Second
)

// tomteWriteMu serialises the lifecycle methods (createTomte / updateTomte /
// deleteTomte / setTomtePaused / runTomte) — shared by the HTTP handlers and
// the tomte_* agent tools — so two concurrent edits of one Tomte cannot
// interleave their thread, schedule and row updates, and Run cannot race
// Pause or Delete. Escalate and the read paths do not take it.
var tomteWriteMu sync.Mutex

// tomteStarts is the per-Tomte race-safe start guard, keyed by
// serverID + ":" + tomteID. Two concurrent POST .../run (a double-click)
// cannot both pass the "nothing is running" check and race into two starts:
// exactly one LoadOrStore wins, the other is a 409.
var tomteStarts sync.Map

// tomteAutonomyToAccessMode is the strict autonomy -> policy mapping. It is
// the ONLY place autonomy turns into behavior, and it yields an existing
// access mode; policy.go's tier table is untouched and still decides every
// effect. Anything outside the three known levels is a loud 400.
func tomteAutonomyToAccessMode(level string) (string, error) {
	switch level {
	case storepkg.TomteAutonomyAskFirst:
		return modeManaged, nil
	case storepkg.TomteAutonomyChores:
		return modeStandard, nil
	case storepkg.TomteAutonomyTrusted:
		return modeUnmanaged, nil
	}
	return "", errInvalid(fmt.Sprintf("autonomy_level must be one of %s, %s, %s (got %q)",
		storepkg.TomteAutonomyAskFirst, storepkg.TomteAutonomyChores, storepkg.TomteAutonomyTrusted, level))
}

// --- wire shapes (parity with web/src/modesApi.ts) ---------------------------

type tomteActiveLoopView struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	Iteration     int    `json:"iteration"`
	MaxIterations int    `json:"max_iterations"`
	Preset        string `json:"preset,omitempty"`
}

type tomteView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Role   string `json:"role"`
	SoulMD string `json:"soul_md"`
	// ProjectIDs stays present (TomteWorkspace reads .find() off it before
	// detail loads); tomteViewOf keeps it an empty slice, never nil.
	ProjectIDs       []string             `json:"project_ids"`
	Harness          string               `json:"harness"`
	EndpointID       *string              `json:"endpoint_id,omitempty"`
	Model            string               `json:"model"`
	Voice            string               `json:"voice,omitempty"`
	AutonomyLevel    string               `json:"autonomy_level"`
	ScheduleID       *string              `json:"schedule_id,omitempty"`
	ScheduleSummary  *string              `json:"schedule_summary,omitempty"`
	LoopPreset       string               `json:"loop_preset,omitempty"`
	ThreadID         string               `json:"thread_id"`
	Paused           bool                 `json:"paused"`
	Mood             string               `json:"mood,omitempty"`
	EvidenceChip     string               `json:"evidence_chip,omitempty"`
	PendingHolds     int                  `json:"pending_holds"`
	PendingQuestions int                  `json:"pending_questions"`
	ActiveLoop       *tomteActiveLoopView `json:"active_loop,omitempty"`
	LastRunAt        *string              `json:"last_run_at,omitempty"`
	CreatedAt        string               `json:"created_at"`
	UpdatedAt        string               `json:"updated_at"`
}

type tomteJournalEntry struct {
	ID           string  `json:"id"`
	Kind         string  `json:"kind"` // loop | turn | schedule | escalation
	Title        string  `json:"title"`
	Status       string  `json:"status"`
	EvidenceChip string  `json:"evidence_chip,omitempty"`
	ExitCode     *int    `json:"exit_code,omitempty"`
	CreatedAt    string  `json:"created_at"`
	FinishedAt   *string `json:"finished_at,omitempty"`
	Summary      string  `json:"summary,omitempty"`
	Origin       string  `json:"origin,omitempty"`
}

// Questions are wire views, not raw store records: web/src/api.ts expects a
// parsed `questions: QuestionItem[]` (and `answers`), which storepkg.UserQuestion
// does not emit (its QuestionsJSON serializes as a raw string, crashing
// QuestionCard). The conversion happens in getTomteDetail via
// userQuestionToView, shared with GET /threads/{id}/questions.
type tomteDetailView struct {
	Tomte     tomteView                 `json:"tomte"`
	Held      []storepkg.DecisionRecord `json:"held"`
	Questions []UserQuestionView        `json:"questions"`
	// SecretRequests are metadata-only request_secret cards (no secret bytes);
	// always a non-nil slice so it serializes as [] when empty.
	SecretRequests []storepkg.SecretRequest `json:"secret_requests"`
	Journal        []tomteJournalEntry      `json:"journal"`
}

// --- the mechanical mood law -------------------------------------------------

// tomteMoodSnapshot is everything the mood law derives: the mood, its mono
// evidence chip, and the counts/loop it was derived from.
type tomteMoodSnapshot struct {
	Mood             string
	EvidenceChip     string
	PendingHolds     int
	PendingQuestions int
	ActiveLoop       *tomteActiveLoopView
	LastRunAt        *string
}

// tomteActivity is the most recent *finished* thing a Tomte did — a loop run
// or a turn — reduced to the one thing the mood law needs: did it succeed.
type tomteActivity struct {
	Outcome    string // tomteOutcomeSuccess | tomteOutcomeFailure | tomteOutcomeNeutral
	Chip       string
	At         time.Time
	FinishedAt time.Time // when the work finished; zero when unknown
	FromLoop   bool
}

const (
	tomteOutcomeSuccess = "success"
	tomteOutcomeFailure = "failure"
	tomteOutcomeNeutral = "neutral" // cancelled / stopped by the operator

	// tomteDoneCooldown is how long a Tomte keeps its "done" mood after its
	// last successful round. Once the cooldown passes with nothing new pending,
	// it goes back to sleep — a success is not a reason to stay lit forever.
	// Failures and operator-attention moods never auto-sleep.
	tomteDoneCooldown = 15 * time.Minute
)

// tomteMoodFacts is the pure input of the mood law.
type tomteMoodFacts struct {
	Paused           bool
	PendingHolds     int
	PendingQuestions int
	ActiveLoop       *tomteActiveLoopView
	SessionLive      bool
	Last             *tomteActivity
	Now              time.Time // clock for the done-cooldown; zero means time.Now().UTC()
}

// deriveTomteMood is the mood law, strictly in priority order (DESIGN.md,
// mirrored by web/src/tomteMood.ts):
//
//  1. a pending hold or question  -> needs_you (the operator comes first)
//  2. a live loop or session      -> working
//  3. last finished activity failed -> unwell (failure outranks done; an
//     error never auto-sleeps)
//  4. last finished activity succeeded -> done, unless it finished more than
//     tomteDoneCooldown ago, in which case -> asleep (a cold success is rest)
//  5. otherwise                   -> asleep (paused / idle)
//
// It is a pure function of server-recorded facts; model output never reaches
// it.
func deriveTomteMood(f tomteMoodFacts) (mood, chip string) {
	if f.PendingHolds > 0 || f.PendingQuestions > 0 {
		var parts []string
		if f.PendingHolds > 0 {
			parts = append(parts, tomtePlural(f.PendingHolds, "hold"))
		}
		if f.PendingQuestions > 0 {
			parts = append(parts, tomtePlural(f.PendingQuestions, "question"))
		}
		return tomteMoodNeedsYou, strings.Join(parts, " · ")
	}
	if f.ActiveLoop != nil || f.SessionLive {
		if f.ActiveLoop != nil {
			it := f.ActiveLoop.Iteration
			if it < 1 {
				it = 1
			}
			return tomteMoodWorking, fmt.Sprintf("loop #%d/%d", it, f.ActiveLoop.MaxIterations)
		}
		return tomteMoodWorking, "running"
	}
	if f.Last != nil {
		switch f.Last.Outcome {
		case tomteOutcomeFailure:
			return tomteMoodUnwell, f.Last.Chip
		case tomteOutcomeSuccess:
			now := f.Now
			if now.IsZero() {
				now = time.Now().UTC()
			}
			if !f.Last.FinishedAt.IsZero() && now.Sub(f.Last.FinishedAt) >= tomteDoneCooldown {
				if f.Paused {
					return tomteMoodAsleep, "paused"
				}
				return tomteMoodAsleep, "idle"
			}
			return tomteMoodDone, f.Last.Chip
		}
	}
	if f.Paused {
		return tomteMoodAsleep, "paused"
	}
	return tomteMoodAsleep, "idle"
}

func tomtePlural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

// tomteAbnormalStops are the native loop's abnormal exits: the turn ended
// without an error but did not finish its work.
var tomteAbnormalStops = map[string]bool{
	"max_turns_reached":     true,
	"repeated_tool_call":    true,
	"tool_errors_exhausted": true,
	"no_actionable_output":  true,
}

// tomteLoopFailure reports whether a loop-run status is a failed end. The
// engine's own statuses are failed and exhausted; the other spellings are
// accepted so a future status vocabulary cannot silently read as success.
func tomteLoopFailure(status string) bool {
	switch status {
	case "failed", "error", "exhausted", "budget_exhausted", "circuit_broken":
		return true
	}
	return false
}

func tomteLoopSuccess(status string) bool {
	return status == "completed" || status == "succeeded"
}

func tomteLoopActive(status string) bool {
	return status == "running" || status == "pending"
}

var tomteExitRE = regexp.MustCompile(`\(exit (-?\d+)\)`)

// tomteLoopExitCode extracts the verify command's exit code the engine
// recorded: the run's reason (circuit breaker) first, then the newest
// iteration summary ("failed (exit N)" / "passed (exit 0)"). nil when the loop
// never ran a check.
func (s *Server) tomteLoopExitCode(run storepkg.LoopRun) *int {
	if m := tomteExitRE.FindStringSubmatch(run.Reason); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return &n
		}
	}
	its, err := s.store.ListLoopIterations(run.ID)
	if err != nil {
		s.event("tomte.journal_unreadable", eventRefs{threadID: run.ThreadID},
			map[string]any{"loop_id": run.ID, "error": err.Error()})
		return nil
	}
	for i := len(its) - 1; i >= 0; i-- {
		if m := tomteExitRE.FindStringSubmatch(its[i].Summary); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				return &n
			}
		}
	}
	return nil
}

func tomteTS(raw string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func tomteTSPtr(p *string, fallback string) time.Time {
	if p != nil {
		if t := tomteTS(*p); !t.IsZero() {
			return t
		}
	}
	return tomteTS(fallback)
}

// tomteLoopActivity reduces a terminal loop run to an outcome + chip.
func (s *Server) tomteLoopActivity(run storepkg.LoopRun) tomteActivity {
	act := tomteActivity{At: tomteTSPtr(run.FinishedAt, run.CreatedAt), FromLoop: true, Outcome: tomteOutcomeNeutral}
	if run.FinishedAt != nil {
		act.FinishedAt = tomteTS(*run.FinishedAt)
	}
	switch {
	case tomteLoopFailure(run.Status):
		act.Outcome = tomteOutcomeFailure
		if code := s.tomteLoopExitCode(run); code != nil && *code != 0 {
			act.Chip = "exit " + strconv.Itoa(*code)
		} else if run.Status == "exhausted" {
			act.Chip = "exhausted"
		} else {
			act.Chip = "failed"
		}
	case tomteLoopSuccess(run.Status):
		act.Outcome = tomteOutcomeSuccess
		act.Chip = "done"
		// A verified loop is done on a recorded exit 0, never on the
		// model's say-so; an unverified one is just done.
		if run.VerifyCommand != "" {
			if code := s.tomteLoopExitCode(run); code != nil && *code == 0 {
				act.Chip = "exit 0"
			}
		}
	}
	return act
}

// tomteTurnActivity reduces a terminal turn to an outcome + chip.
func tomteTurnActivity(t storepkg.Turn) tomteActivity {
	act := tomteActivity{At: tomteTSPtr(t.FinishedAt, t.StartedAt), Outcome: tomteOutcomeNeutral}
	if t.FinishedAt != nil {
		act.FinishedAt = tomteTS(*t.FinishedAt)
	}
	stop := ""
	if t.StopReason != nil {
		stop = *t.StopReason
	}
	switch {
	case t.State == "error":
		act.Outcome = tomteOutcomeFailure
		act.Chip = "failed"
		if stop != "" {
			act.Chip = stop
		}
	case stop != "" && tomteAbnormalStops[stop]:
		act.Outcome = tomteOutcomeFailure
		act.Chip = stop
	case t.State == "finished":
		act.Outcome = tomteOutcomeSuccess
		act.Chip = "done"
	}
	return act
}

// computeTomteMood gathers the server's recorded facts for a Tomte's thread
// and applies the mood law. Everything is read from the store, the decision
// queue and the in-process running-session slot.
func (s *Server) computeTomteMood(t storepkg.Tomte) tomteMoodSnapshot {
	snap := tomteMoodSnapshot{}
	facts := tomteMoodFacts{Paused: t.Paused}

	for _, rec := range s.store.ListDecisions(t.ThreadID) {
		if rec.Status == statusPending {
			facts.PendingHolds++
		}
	}
	facts.PendingQuestions = s.store.CountPendingUserQuestions(t.ThreadID)
	snap.PendingHolds, snap.PendingQuestions = facts.PendingHolds, facts.PendingQuestions

	var latestLoop *storepkg.LoopRun
	runs, err := s.store.ListLoopRuns(t.ThreadID, 0)
	if err != nil {
		// Loud, and the mood still resolves from the other facts: an
		// unreadable loop table must not hide a pending hold.
		s.event("tomte.mood_unreadable", eventRefs{threadID: t.ThreadID}, map[string]any{"source": "loop_runs", "error": err.Error()})
	}
	for i := range runs {
		run := runs[i]
		if tomteLoopActive(run.Status) {
			if facts.ActiveLoop == nil {
				facts.ActiveLoop = &tomteActiveLoopView{
					ID: run.ID, Status: run.Status, Iteration: run.CurrentIteration,
					MaxIterations: run.MaxIterations, Preset: run.Kind,
				}
			}
			continue
		}
		if latestLoop == nil && loopTerminal(run.Status) {
			latestLoop = &runs[i]
		}
	}
	_, facts.SessionLive = s.runningSession(t.ThreadID)

	var lastAct *tomteActivity
	if latestLoop != nil {
		a := s.tomteLoopActivity(*latestLoop)
		lastAct = &a
	}
	turns := s.store.ListTurns(t.ThreadID)
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].State == "running" {
			continue
		}
		a := tomteTurnActivity(turns[i])
		// The most recent finished activity wins; on a tie the loop does,
		// because a loop's last turn ends no later than the loop itself.
		if lastAct == nil || a.At.After(lastAct.At) {
			lastAct = &a
		}
		break
	}
	facts.Last = lastAct

	// last_run_at: the newest start among turns and loops.
	var newest time.Time
	var newestRaw string
	consider := func(raw string) {
		if ts := tomteTS(raw); !ts.IsZero() && ts.After(newest) {
			newest, newestRaw = ts, raw
		}
	}
	for _, tr := range turns {
		consider(tr.StartedAt)
	}
	for _, run := range runs {
		if run.StartedAt != nil {
			consider(*run.StartedAt)
		} else {
			consider(run.CreatedAt)
		}
	}
	if newestRaw != "" {
		snap.LastRunAt = &newestRaw
	}

	snap.ActiveLoop = facts.ActiveLoop
	snap.Mood, snap.EvidenceChip = deriveTomteMood(facts)
	return snap
}

// --- views -------------------------------------------------------------------

func (s *Server) tomteScheduleSummary(t storepkg.Tomte) *string {
	if t.ScheduleID == nil {
		return nil
	}
	task, ok := s.store.GetScheduledTask(*t.ScheduleID)
	if !ok {
		out := "schedule missing"
		return &out
	}
	spec, err := parseScheduleSpec(task.ScheduleJSON, 1)
	if err != nil {
		out := task.ScheduleType
		return &out
	}
	var sum string
	switch spec.Type {
	case storepkg.ScheduleTypeInterval:
		sum = "every " + (time.Duration(spec.EveryMs) * time.Millisecond).String()
	case storepkg.ScheduleTypeFixedTime:
		times := spec.TimesOfDay
		if len(times) == 0 {
			times = []string{spec.TimeOfDay}
		}
		sum = "at " + strings.Join(times, ", ")
		if len(spec.Weekdays) > 0 {
			days := make([]string, 0, len(spec.Weekdays))
			for _, d := range spec.Weekdays {
				days = append(days, time.Weekday(d % 7).String()[:3])
			}
			sum += " " + strings.Join(days, ",")
		}
	default:
		sum = spec.Type
	}
	if !task.Enabled {
		sum += " (off)"
	}
	return &sum
}

func (s *Server) tomteViewOf(t storepkg.Tomte) tomteView {
	snap := s.computeTomteMood(t)
	projects := t.ProjectIDs
	if projects == nil {
		projects = []string{}
	}
	return tomteView{
		ID: t.ID, Name: t.Name, Role: t.Role, SoulMD: t.SoulMD, ProjectIDs: projects,
		Harness: t.Harness, EndpointID: t.EndpointID, Model: t.Model, Voice: t.Voice, AutonomyLevel: t.AutonomyLevel,
		ScheduleID: t.ScheduleID, ScheduleSummary: s.tomteScheduleSummary(t), LoopPreset: t.LoopPreset,
		ThreadID: t.ThreadID, Paused: t.Paused,
		Mood: snap.Mood, EvidenceChip: snap.EvidenceChip,
		PendingHolds: snap.PendingHolds, PendingQuestions: snap.PendingQuestions,
		ActiveLoop: snap.ActiveLoop, LastRunAt: snap.LastRunAt,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}
}

func tomteExcerpt(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

// tomteJournal is the Tomte's recent history, newest first, capped: loop
// runs, turns, scheduled-round dispatches and escalations. Each entry carries
// the same mechanical evidence chip the mood law uses.
func (s *Server) tomteJournal(t storepkg.Tomte, limit int) []tomteJournalEntry {
	if limit <= 0 || limit > tomteJournalCap {
		limit = tomteJournalCap
	}
	out := []tomteJournalEntry{}

	var loopRuns []storepkg.LoopRun
	if runs, err := s.store.ListLoopRuns(t.ThreadID, tomteJournalCap); err != nil {
		s.event("tomte.journal_unreadable", eventRefs{threadID: t.ThreadID}, map[string]any{"source": "loop_runs", "error": err.Error()})
	} else {
		loopRuns = runs
		for _, run := range runs {
			e := tomteJournalEntry{
				ID: run.ID, Kind: "loop", Status: run.Status, CreatedAt: run.CreatedAt,
				FinishedAt: run.FinishedAt, Summary: tomteExcerpt(run.Reason, 280),
				Origin: messageOriginLoop,
			}
			e.Title = run.Kind
			if run.Goal != "" {
				e.Title += ": " + tomteExcerpt(run.Goal, 80)
			}
			switch {
			case tomteLoopActive(run.Status):
				e.EvidenceChip = fmt.Sprintf("loop #%d/%d", max(run.CurrentIteration, 1), run.MaxIterations)
			case loopTerminal(run.Status) || tomteLoopFailure(run.Status) || tomteLoopSuccess(run.Status):
				e.EvidenceChip = s.tomteLoopActivity(run).Chip
				if e.EvidenceChip == "" {
					e.EvidenceChip = run.Status
				}
				e.ExitCode = s.tomteLoopExitCode(run)
			}
			out = append(out, e)
		}
	}

	turns := s.store.ListTurns(t.ThreadID)
	if len(turns) > tomteJournalCap {
		turns = turns[len(turns)-tomteJournalCap:]
	}
	turnSessionIDs := make([]string, 0, len(turns))
	for _, tr := range turns {
		if tr.SessionID != nil {
			turnSessionIDs = append(turnSessionIDs, *tr.SessionID)
		}
	}
	runEventsBySession := s.store.ListEventsBySessions(turnSessionIDs, []string{"tomte.run_started"})
	for _, tr := range turns {
		e := tomteJournalEntry{ID: tr.ID, Kind: "turn", Status: tr.State, CreatedAt: tr.StartedAt, FinishedAt: tr.FinishedAt, Title: "turn"}
		if tr.State == "running" {
			e.EvidenceChip = "running"
		} else {
			e.EvidenceChip = tomteTurnActivity(tr).Chip
			if e.EvidenceChip == "" {
				e.EvidenceChip = tr.State
			}
		}
		turnOrigin := ""
		if tr.SessionID != nil && len(runEventsBySession[*tr.SessionID]) > 0 {
			turnOrigin = messageOriginRound
		} else if turnInLoopWindow(tr.StartedAt, loopRuns) {
			turnOrigin = messageOriginLoop
		}
		var firstUserText string
		var hasUserMsg bool
		for _, m := range s.store.ListMessagesByTurn(tr.ID) {
			if m.Role == "user" && !hasUserMsg {
				hasUserMsg = true
				firstUserText = m.Text
				e.Title = tomteExcerpt(m.Text, 80)
			}
			if m.Role == "assistant" && strings.TrimSpace(m.Text) != "" {
				e.Summary = tomteExcerpt(m.Text, 280)
			}
		}
		if hasUserMsg {
			e.Origin = classifyMessageOrigin(firstUserText, true, turnOrigin)
		} else if turnOrigin != "" {
			e.Origin = turnOrigin
		} else {
			e.Origin = messageOriginOperator
		}
		out = append(out, e)
	}

	if t.ScheduleID != nil {
		for _, run := range s.store.ListScheduledTaskRuns(*t.ScheduleID, 20) {
			e := tomteJournalEntry{ID: run.ID, Kind: "schedule", Title: "scheduled round (" + run.Trigger + ")", Status: run.State, EvidenceChip: run.State, CreatedAt: run.CreatedAt, FinishedAt: run.DispatchedAt, Origin: messageOriginRound}
			if run.Error != nil {
				e.Summary = tomteExcerpt(*run.Error, 280)
			}
			out = append(out, e)
		}
	}

	for _, th := range s.tomteEscalations(t) {
		out = append(out, tomteJournalEntry{ID: th.ID, Kind: "escalation", Title: th.Title, Status: "escalated", EvidenceChip: "escalated", CreatedAt: th.CreatedAt})
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// tomteEscalations are the project threads derived from this Tomte's thread.
func (s *Server) tomteEscalations(t storepkg.Tomte) []storepkg.Thread {
	var out []storepkg.Thread
	for _, th := range s.store.ListThreadsBySource(t.ThreadID) {
		if th.ProjectID == storepkg.ChatScratchProjectID {
			continue
		}
		if p, ok := s.store.GetProject(th.ProjectID); !ok || p.ArchivedAt != nil {
			continue
		}
		out = append(out, th)
	}
	return out
}

// --- soul + scheduler hooks (wired by the server in Wave 3) -------------------

// tomtePromptPrefix is the standing context a Tomte's turns start with: who
// it is, its role, the autonomy label, where it works, its soul document, and
// the reminder that gates are the server's, not its own. "" for a thread that
// is not a Tomte's. The soul is bounded (tomtePromptPrefixSoulMax); a longer
// one is cut at a rune boundary and says so.
func (s *Server) tomtePromptPrefix(threadID string) string {
	t, ok := s.store.GetTomteByThreadID(threadID)
	if !ok {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# You are %s, a tomte — %s\n\n", t.Name, t.Role)
	mode, _ := tomteAutonomyToAccessMode(t.AutonomyLevel)
	fmt.Fprintf(&b, "Autonomy: %s (access mode %s).\n", t.AutonomyLevel, mode)
	if len(t.ProjectIDs) == 0 {
		b.WriteString("Assigned projects: none (you work in your own scratch directory).\n")
	} else {
		b.WriteString("Assigned projects:\n")
		for _, id := range t.ProjectIDs {
			if p, ok := s.store.GetProject(id); ok {
				name := p.Name
				if name == "" {
					name = filepath.Base(p.Path)
				}
				fmt.Fprintf(&b, "- %s (%s)\n", name, p.Path)
			} else {
				fmt.Fprintf(&b, "- %s (no longer exists)\n", id)
			}
		}
	}
	b.WriteString("\nGates and holds are enforced by the Workbench server, not by you: " +
		"a held step waits for the operator, a denied step does not run, and neither is yours to bypass or to declare passed. " +
		"Report evidence (exit codes, file:line), not impressions.\n")
	b.WriteString("\n## Communication style\n\n" +
		"Reply like a sharp teammate checking in: 2-4 short, plain sentences, bottom line first — what you did, why it matters, " +
		"and where the full details live (PR link, commit, or log). For example: \"Tightened the SSH rules on build-host and ran the " +
		"checks — all green. Peer review passed and PR #521 is ready to merge; full details are in the PR.\"\n" +
		"Do not dump half-page tables, raw file walls, or full command logs in chat unless the operator explicitly asks for full " +
		"details or an audit. Put the thorough detail where it belongs — in PR descriptions, commit messages, and tool calls — " +
		"and keep chat to the summary.\n")
	soul := strings.TrimSpace(t.SoulMD)
	if soul != "" {
		b.WriteString("\n## Soul\n\n")
		if len(soul) > tomtePromptPrefixSoulMax {
			cut := soul[:tomtePromptPrefixSoulMax]
			for !utf8.ValidString(cut) {
				cut = cut[:len(cut)-1]
			}
			soul = cut + "\n[soul truncated at 16 KiB]"
		}
		b.WriteString(soul)
		b.WriteString("\n")
	}
	s.writeTomteSkillsSection(&b, t.ID)
	return b.String()
}

// writeTomteSkillsSection appends the "## Tomte Skills" block for the Tomte
// (or nothing when it has none): every ENABLED skill whose scope is empty or
// names this Tomte, in deterministic order (the store query orders name ASC,
// id ASC). The section is bounded (tomtePromptPrefixSkillsMax bytes); a
// truncated tail says so cleanly rather than cutting mid-sentence silently.
func (s *Server) writeTomteSkillsSection(b *strings.Builder, tomteID string) {
	skills := s.store.ListEnabledTomteSkillsForTomte(tomteID)
	if len(skills) == 0 {
		return
	}
	var sec strings.Builder
	sec.WriteString("\n## Tomte Skills\n\nThese standing skills apply to you in every turn:\n")
	for _, sk := range skills {
		sec.WriteString("\n### " + sk.Name + "\n")
		if d := strings.TrimSpace(sk.Description); d != "" {
			sec.WriteString(d + "\n")
		}
		if body := strings.TrimSpace(sk.BodyMD); body != "" {
			sec.WriteString(body + "\n")
		}
	}
	out := sec.String()
	if len(out) > tomtePromptPrefixSkillsMax {
		cut := out[:tomtePromptPrefixSkillsMax]
		for !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
		out = cut + "\n[skills truncated at 12 KiB]"
	}
	b.WriteString(out)
}

// isTomteSchedule reports whether scheduleID belongs to a Tomte. Tomte
// schedules are the one schedule kind that must NOT tag their threads with
// ThreadKindScheduled — Tomte isolation keeps its own kind ("tomte") intact.
func (s *Server) isTomteSchedule(scheduleID string) bool {
	if scheduleID == "" {
		return false
	}
	for _, t := range s.store.ListTomtes() {
		if t.ScheduleID != nil && *t.ScheduleID == scheduleID {
			return true
		}
	}
	return false
}

// isTomtePausedForSchedule reports whether scheduleID is a paused Tomte's
// schedule, so the scheduler can skip it cleanly (in addition to pause
// disabling the task itself).
func (s *Server) isTomtePausedForSchedule(scheduleID string) bool {
	if scheduleID == "" {
		return false
	}
	for _, t := range s.store.ListTomtes() {
		if t.ScheduleID != nil && *t.ScheduleID == scheduleID && t.Paused {
			return true
		}
	}
	return false
}

// tomteRoundPrompt is the user turn a round starts with: the same text for a
// scheduled round and an operator's Run, so the two are the same behavior.
func tomteRoundPrompt(t storepkg.Tomte) string {
	var b strings.Builder
	b.WriteString("Begin your round.")
	switch t.LoopPreset {
	case "":
	case "verify-fix":
		b.WriteString(" Run the project's verification (build, vet, tests, lint), triage anything that fails, and fix what is within your boundary. Quote exact exit codes and file:line locations.")
	case "audit":
		b.WriteString(" Audit read-only: inspect your assigned projects against your role, and report concrete findings with file:line evidence. Make no changes.")
	case "implement-review-fix":
		b.WriteString(" Pick the next small, well-scoped piece of work for your role, implement it, review your own diff critically, and fix what the review finds.")
	default:
		b.WriteString(" Follow your loop preset " + strconv.Quote(t.LoopPreset) + " as described in your soul.")
	}
	b.WriteString(" When the round is over, report back concisely in 2-4 plain sentences: what you changed, what you observed, " +
		"and whether anything needs the operator — link to the PR or log for full details.")
	return b.String()
}

// --- routes -------------------------------------------------------------------

func (s *Server) registerTomteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/tomtes", s.handleListTomtes)
	mux.HandleFunc("POST /api/v1/tomtes", s.handleCreateTomte)
	mux.HandleFunc("GET /api/v1/tomtes/{id}", s.handleGetTomte)
	mux.HandleFunc("PATCH /api/v1/tomtes/{id}", s.handleUpdateTomte)
	mux.HandleFunc("DELETE /api/v1/tomtes/{id}", s.handleDeleteTomte)
	mux.HandleFunc("POST /api/v1/tomtes/{id}/pause", s.handlePauseTomte)
	mux.HandleFunc("POST /api/v1/tomtes/{id}/wake", s.handleWakeTomte)
	mux.HandleFunc("POST /api/v1/tomtes/{id}/run", s.handleRunTomte)
	mux.HandleFunc("POST /api/v1/tomtes/{id}/escalate", s.handleEscalateTomte)
	// Tomte skills library: standing Markdown instructions injected into every
	// applicable Tomte turn (tomte_skills.go).
	mux.HandleFunc("GET /api/v1/tomte-skills", s.handleListTomteSkills)
	mux.HandleFunc("POST /api/v1/tomte-skills", s.handleCreateTomteSkill)
	mux.HandleFunc("PATCH /api/v1/tomte-skills/{id}", s.handleUpdateTomteSkill)
	mux.HandleFunc("DELETE /api/v1/tomte-skills/{id}", s.handleDeleteTomteSkill)
}

// --- request parsing + validation ---------------------------------------------

// tomteScheduleInput is the wire schedule: interval or fixed_time only (a
// Tomte is never driven by an inbound webhook).
type tomteScheduleInput struct {
	Type       string   `json:"type"`
	EveryMs    int64    `json:"every_ms"`
	TimeOfDay  string   `json:"time_of_day"`
	TimesOfDay []string `json:"times_of_day"`
	Weekdays   []int    `json:"weekdays"`
	Enabled    *bool    `json:"enabled"`
}

func (in tomteScheduleInput) spec() map[string]any {
	m := map[string]any{"type": in.Type}
	if in.EveryMs != 0 {
		m["everyMs"] = in.EveryMs
	}
	if in.TimeOfDay != "" {
		m["timeOfDay"] = in.TimeOfDay
	}
	if len(in.TimesOfDay) > 0 {
		m["timesOfDay"] = in.TimesOfDay
	}
	if len(in.Weekdays) > 0 {
		m["weekdays"] = in.Weekdays
	}
	return m
}

// tomteWriteRequest is the create/patch body. Pointers distinguish "absent"
// from "set to zero" for the partial update; Schedule distinguishes absent,
// null (remove) and an object.
type tomteWriteRequest struct {
	Name          *string         `json:"name"`
	Role          *string         `json:"role"`
	SoulMD        *string         `json:"soul_md"`
	ProjectIDs    *[]string       `json:"project_ids"`
	Harness       *string         `json:"harness"`
	EndpointID    *string         `json:"endpoint_id"`
	Model         *string         `json:"model"`
	Voice         *string         `json:"voice"`
	AutonomyLevel *string         `json:"autonomy_level"`
	LoopPreset    *string         `json:"loop_preset"`
	Paused        *bool           `json:"paused"`
	Schedule      json.RawMessage `json:"schedule"`
}

func tomteDecode(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, tomteRequestMax))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errInvalid("invalid JSON body: " + err.Error())
	}
	return nil
}

func tomteSingleLine(field, v string, max int, required bool) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		if required {
			return "", errInvalid(field + " is required")
		}
		return "", nil
	}
	if strings.ContainsAny(v, "\r\n") {
		return "", errInvalid(field + " must be one line")
	}
	if utf8.RuneCountInString(v) > max {
		return "", errInvalid(fmt.Sprintf("%s must be at most %d characters", field, max))
	}
	return v, nil
}

// tomteProjects validates a project assignment: every id exists, is live, and
// is not the hidden chat scratch project. Duplicates collapse.
func (s *Server) tomteProjects(ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, errInvalid("project_ids must not contain an empty id")
		}
		if id == storepkg.ChatScratchProjectID {
			return nil, errInvalid("project_ids must not contain " + storepkg.ChatScratchProjectID + " (the hidden chat scratch project)")
		}
		p, ok := s.store.GetProject(id)
		if !ok {
			return nil, errInvalid("unknown project " + id)
		}
		if p.ArchivedAt != nil {
			return nil, errInvalid("project " + id + " is archived")
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

func tomteTitle(name, role string) string {
	title := name
	if role != "" {
		title = name + " — " + role
	}
	if utf8.RuneCountInString(title) > threadTitleMax {
		title = string([]rune(title)[:threadTitleMax-1]) + "…"
	}
	return title
}

// tomteSchedule parses and validates a schedule object (not null).
func (s *Server) tomteSchedule(raw json.RawMessage) (tomteScheduleInput, error) {
	var in tomteScheduleInput
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, errInvalid("invalid schedule: " + err.Error())
	}
	in.Type = strings.TrimSpace(in.Type)
	if in.Type != storepkg.ScheduleTypeInterval && in.Type != storepkg.ScheduleTypeFixedTime {
		return in, errInvalid("schedule.type must be interval or fixed_time")
	}
	if _, err := parseScheduleSpec(in.spec(), s.scheduler.getMinIntervalMs()); err != nil {
		return in, err
	}
	return in, nil
}

func tomteScheduleIsNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// resolveTomteEndpoint turns an operator- or agent-supplied endpoint reference
// into an endpoint id. Empty (after trimming) means "no endpoint" and returns
// "". Otherwise the reference is an exact endpoint id, or failing that a
// case-insensitive name among the live (non-archived) endpoints; an ambiguous
// or unknown reference is a loud invalid error, an archived id a conflict.
func (s *Server) resolveTomteEndpoint(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if ep, ok := s.store.GetEndpoint(raw); ok {
		if ep.ArchivedAt != nil {
			return "", errConflict("endpoint " + ep.ID + " is archived: pick another")
		}
		return ep.ID, nil
	}
	var matches []storepkg.InferenceEndpoint
	for _, ep := range s.store.ListEndpoints() {
		if ep.ArchivedAt == nil && strings.EqualFold(strings.TrimSpace(ep.Name), raw) {
			matches = append(matches, ep)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0].ID, nil
	case 0:
		return "", errInvalid("unknown endpoint " + raw + ": " + s.knownEndpoints())
	}
	ids := make([]string, 0, len(matches))
	for _, ep := range matches {
		ids = append(ids, ep.ID)
	}
	return "", errInvalid("ambiguous endpoint name " + raw + ": matches " + strings.Join(ids, ", ") + " — use the endpoint id")
}

// --- thread creation ----------------------------------------------------------

// tomteScratchDir is the Tomte's own working directory when it has no git
// project to work in (no projects assigned, or the first one is not a git
// repo). Never removed by the server: what a Tomte wrote there is the
// operator's to look at.
func (s *Server) tomteScratchDir(tomteID string) (string, error) {
	dir := filepath.Join(s.dataDir, "tomte-scratch", tomteID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", errInternal("create tomte scratch directory: " + err.Error())
	}
	return dir, nil
}

// createTomteThread creates the backing kind=tomte thread. With a git first
// project the thread gets its own isolated, owned worktree (branch
// wb/tomte/<tomteID>, off the project HEAD) so a Tomte can never dirty or
// branch the operator's root checkout; otherwise it works in an isolated
// scratch directory anchored on the first project, or on the hidden chat
// scratch project when there is none.
func (s *Server) createTomteThread(ctx context.Context, t storepkg.Tomte, title string) (storepkg.Thread, error) {
	var anchor storepkg.Project
	if len(t.ProjectIDs) > 0 {
		p, ok := s.store.GetProject(t.ProjectIDs[0])
		if !ok {
			return storepkg.Thread{}, errInvalid("unknown project " + t.ProjectIDs[0])
		}
		anchor = p
		if p.IsGitRepo {
			// A Tomte's backing thread takes the validated selector set
			// explicitly below (patchThread); the smart first-run default
			// must not preempt it, so the harness stays native here.
			th, err := s.createThread(ctx, p.ID, createThreadRequest{
				Title:     title,
				HarnessID: harness.NativeID,
				WorkspaceStrategy: &WorkspaceStrategy{
					Type:   storepkg.WorkspaceStrategyWorktree,
					Branch: "wb/tomte/" + t.ID,
				},
			})
			if err != nil {
				return storepkg.Thread{}, err
			}
			th.Kind = storepkg.ThreadKindTomte
			if err := s.store.UpdateThread(th); err != nil {
				s.rollbackThread(th.ID)
				return storepkg.Thread{}, err
			}
			return th, nil
		}
	} else {
		chatDir := filepath.Join(s.dataDir, "chat-scratch")
		if err := os.MkdirAll(chatDir, 0o700); err != nil {
			return storepkg.Thread{}, errInternal("create chat scratch directory: " + err.Error())
		}
		p, err := s.store.EnsureChatScratchProject(chatDir)
		if err != nil {
			return storepkg.Thread{}, err
		}
		anchor = p
	}
	dir, err := s.tomteScratchDir(t.ID)
	if err != nil {
		return storepkg.Thread{}, err
	}
	th, err := s.store.CreateThread(storepkg.Thread{
		ProjectID: anchor.ID, Title: title, WorktreePath: dir,
		WorkspaceStrategy:  storepkg.WorkspaceStrategyExistingWorktree,
		WorkspaceOwnership: storepkg.WorkspaceOwnershipExternal,
		Kind:               storepkg.ThreadKindTomte,
	})
	if err != nil {
		return storepkg.Thread{}, err
	}
	s.event("thread.created", eventRefs{projectID: anchor.ID, threadID: th.ID},
		map[string]any{"kind": storepkg.ThreadKindTomte, "worktree": dir, "note": "tomte scratch directory"})
	return th, nil
}

// tomteAncestryDepth bounds the lineage walk in tomteForThreadAncestry.
const tomteAncestryDepth = 16

// tomteForThreadAncestry returns the Tomte a thread belongs to: the Tomte it
// backs, or — walking the launched-by, parent, forked-from and source links,
// breadth first, cycle-guarded and depth-bounded — the Tomte whose thread
// (transitively) created it. It only ever widens who is treated as a Tomte,
// so a Tomte cannot shed its policy scope by launching a thread to act for it.
func (s *Server) tomteForThreadAncestry(threadID string) (storepkg.Tomte, bool) {
	visited := map[string]bool{}
	level := []string{threadID}
	for depth := 0; depth <= tomteAncestryDepth && len(level) > 0; depth++ {
		var next []string
		for _, id := range level {
			if id == "" || visited[id] {
				continue
			}
			visited[id] = true
			if tm, ok := s.store.GetTomteByThreadID(id); ok {
				return tm, true
			}
			th, ok := s.store.GetThread(id)
			if !ok {
				continue
			}
			for _, link := range []*string{th.LaunchedByThreadID, th.ParentThreadID, th.ForkedFromThreadID, th.SourceThreadID} {
				if link != nil && *link != "" {
					next = append(next, *link)
				}
			}
		}
		level = next
	}
	return storepkg.Tomte{}, false
}

// tomtePolicyScopeFor builds the policy boundary carried by a Tomte's session
// (and by every session descended from it).
func (s *Server) tomtePolicyScopeFor(tm storepkg.Tomte) *tomtePolicyScope {
	scope := &tomtePolicyScope{
		TomteID:    tm.ID,
		ProjectIDs: map[string]bool{},
		ThreadProject: func(tid string) string {
			// A tomte_* target resolves to its backing thread first, so a
			// Tomte cannot dodge tomte.project.outside_scope by passing its
			// Tomte ID instead of the thread ID.
			if target, ok := s.store.GetThread(s.resolveThreadSendTarget(tid)); ok {
				return target.ProjectID
			}
			return ""
		},
	}
	if tm.ScheduleID != nil {
		scope.ScheduleID = *tm.ScheduleID
	}
	for _, pid := range tm.ProjectIDs {
		scope.ProjectIDs[pid] = true
	}
	return scope
}

// --- schedule sync ------------------------------------------------------------

// tomteApplySchedule creates, updates or removes the Tomte's linked scheduled
// task. raw is the request's schedule field: empty = leave alone, null =
// remove, object = create/replace. paused forces the task off.
func (s *Server) tomteApplySchedule(ctx context.Context, t *storepkg.Tomte, th storepkg.Thread, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	if tomteScheduleIsNull(raw) {
		if t.ScheduleID != nil {
			if _, err := s.deleteScheduledTask(ctx, *t.ScheduleID); err != nil {
				var nf storepkg.NotFound
				if !errors.As(err, &nf) {
					return err
				}
				s.event("tomte.schedule_missing", eventRefs{threadID: t.ThreadID}, map[string]any{"tomte_id": t.ID, "schedule_id": *t.ScheduleID})
			}
			t.ScheduleID = nil
		}
		return nil
	}
	in, err := s.tomteSchedule(raw)
	if err != nil {
		return err
	}
	enabled := (in.Enabled == nil || *in.Enabled) && !t.Paused
	prompt := tomteRoundPrompt(*t)
	if t.ScheduleID != nil {
		if _, ok := s.store.GetScheduledTask(*t.ScheduleID); ok {
			_, _, err := s.updateScheduledTask(ctx, *t.ScheduleID, updateScheduledTaskInput{
				Schedule: in.spec(), HasSchedule: true, Enabled: &enabled, Prompt: &prompt,
			})
			return err
		}
		s.event("tomte.schedule_missing", eventRefs{threadID: t.ThreadID}, map[string]any{"tomte_id": t.ID, "schedule_id": *t.ScheduleID, "action": "recreated"})
		t.ScheduleID = nil
	}
	bind := true
	res, err := s.createScheduledTask(ctx, createScheduledTaskInput{
		ProjectID: th.ProjectID, CallingThreadID: th.ID, Title: "Tomte round: " + t.Name,
		Prompt: prompt, Schedule: in.spec(), BindToCurrentThread: &bind, Enabled: &enabled,
		ClientRequestID: "tomte:" + t.ID,
	})
	if err != nil {
		return err
	}
	id := res.Task.ID
	t.ScheduleID = &id
	return nil
}

// tomteSetScheduleEnabled flips the linked task. A task that has gone missing
// is an event, not a failure of the pause/wake itself.
func (s *Server) tomteSetScheduleEnabled(ctx context.Context, t storepkg.Tomte, enabled bool) error {
	if t.ScheduleID == nil {
		return nil
	}
	if _, ok := s.store.GetScheduledTask(*t.ScheduleID); !ok {
		s.event("tomte.schedule_missing", eventRefs{threadID: t.ThreadID}, map[string]any{"tomte_id": t.ID, "schedule_id": *t.ScheduleID})
		return nil
	}
	_, _, err := s.updateScheduledTask(ctx, *t.ScheduleID, updateScheduledTaskInput{Enabled: &enabled})
	return err
}

// --- handlers -----------------------------------------------------------------

func (s *Server) handleListTomtes(w http.ResponseWriter, r *http.Request) {
	all := s.store.ListTomtes()
	out := make([]tomteView, 0, len(all))
	for _, t := range all {
		out = append(out, s.tomteViewOf(t))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetTomte(w http.ResponseWriter, r *http.Request) {
	detail, err := s.getTomteDetail(r.PathValue("id"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// getTomteDetail is the one read path behind GET /tomtes/{id} and the
// tomte_get agent tool: the view plus its pending holds, pending questions and
// journal. Read-only; takes no tomteWriteMu.
func (s *Server) getTomteDetail(id string) (tomteDetailView, error) {
	t, ok := s.store.GetTomte(id)
	if !ok {
		return tomteDetailView{}, errNotFound("tomte " + id)
	}
	held := []storepkg.DecisionRecord{}
	for _, rec := range s.store.ListDecisions(t.ThreadID) {
		if rec.Status == statusPending {
			held = append(held, rec)
		}
	}
	views := s.store.ListPendingUserQuestions(t.ThreadID)
	questions := make([]UserQuestionView, 0, len(views))
	for _, q := range views {
		questions = append(questions, userQuestionToView(q))
	}
	secretRequests := []storepkg.SecretRequest{}
	if t.ThreadID != "" {
		secretRequests = s.store.ListSecretRequests(t.ThreadID)
		if secretRequests == nil {
			secretRequests = []storepkg.SecretRequest{}
		}
	}
	return tomteDetailView{
		Tomte: s.tomteViewOf(t), Held: held, Questions: questions,
		SecretRequests: secretRequests, Journal: s.tomteJournal(t, tomteJournalCap),
	}, nil
}

func (s *Server) handleCreateTomte(w http.ResponseWriter, r *http.Request) {
	var req tomteWriteRequest
	if err := tomteDecode(w, r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	t, err := s.createTomte(r.Context(), req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.tomteViewOf(t))
}

func (s *Server) createTomte(ctx context.Context, req tomteWriteRequest) (storepkg.Tomte, error) {
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	name, err := tomteSingleLine("name", deref(req.Name), tomteNameMax, true)
	if err != nil {
		return storepkg.Tomte{}, err
	}
	role, err := tomteSingleLine("role", deref(req.Role), tomteRoleMax, true)
	if err != nil {
		return storepkg.Tomte{}, err
	}
	preset, err := tomteSingleLine("loop_preset", deref(req.LoopPreset), tomteLoopPresetMax, false)
	if err != nil {
		return storepkg.Tomte{}, err
	}
	voice, err := tomteSingleLine("voice", deref(req.Voice), tomteVoiceMax, false)
	if err != nil {
		return storepkg.Tomte{}, err
	}
	soul := deref(req.SoulMD)
	if len(soul) > tomteSoulStoreMax {
		return storepkg.Tomte{}, errInvalid(fmt.Sprintf("soul_md must be at most %d bytes", tomteSoulStoreMax))
	}
	level := strings.TrimSpace(deref(req.AutonomyLevel))
	if level == "" {
		level = storepkg.TomteAutonomyAskFirst
	}
	mode, err := tomteAutonomyToAccessMode(level)
	if err != nil {
		return storepkg.Tomte{}, err
	}
	var projects []string
	if req.ProjectIDs != nil {
		if projects, err = s.tomteProjects(*req.ProjectIDs); err != nil {
			return storepkg.Tomte{}, err
		}
	}
	harnessID := strings.TrimSpace(deref(req.Harness))
	var probe storepkg.Thread
	if err := s.applyHarnessChoice(&probe, harnessID); err != nil {
		return storepkg.Tomte{}, err
	}
	harnessID = probe.HarnessID
	if !s.pluginModeAllowed(harnessID, mode) {
		return storepkg.Tomte{}, errNeedsSandbox(harnessID, mode)
	}
	var endpoint *string
	if req.EndpointID != nil {
		id, err := s.resolveTomteEndpoint(*req.EndpointID)
		if err != nil {
			return storepkg.Tomte{}, err
		}
		if id != "" {
			endpoint = &id
		}
	}
	if len(req.Schedule) > 0 && !tomteScheduleIsNull(req.Schedule) {
		if _, err := s.tomteSchedule(req.Schedule); err != nil {
			return storepkg.Tomte{}, err
		}
	}

	tomteWriteMu.Lock()
	defer tomteWriteMu.Unlock()

	t, err := s.store.CreateTomte(storepkg.Tomte{
		Name: name, Role: role, SoulMD: soul, ProjectIDs: projects, Harness: harnessID,
		EndpointID: endpoint, Model: strings.TrimSpace(deref(req.Model)), Voice: voice, AutonomyLevel: level,
		LoopPreset: preset, Paused: req.Paused != nil && *req.Paused,
	})
	if err != nil {
		return storepkg.Tomte{}, err
	}
	rollback := func(th *storepkg.Thread) {
		if th != nil {
			s.rollbackThread(th.ID)
		}
		if err := s.store.DeleteTomte(t.ID); err != nil {
			s.event("tomte.rollback_failed", eventRefs{}, map[string]any{"tomte_id": t.ID, "error": err.Error()})
		}
	}
	th, err := s.createTomteThread(ctx, t, tomteTitle(name, role))
	if err != nil {
		rollback(nil)
		return storepkg.Tomte{}, err
	}
	// The thread's selectors go through the one validated path (endpoint,
	// harness, model against the endpoint, access mode vs. sandbox), so a
	// Tomte can never hold a combination a thread PATCH would refuse.
	patch := patchThreadRequest{AccessMode: &mode}
	if harnessID != harness.NativeID {
		patch.HarnessID = &harnessID
	}
	if endpoint != nil {
		patch.EndpointID = endpoint
	}
	if t.Model != "" {
		m := t.Model
		patch.Model = &m
	}
	if _, err := s.patchThread(ctx, th.ID, patch); err != nil {
		rollback(&th)
		return storepkg.Tomte{}, err
	}
	t.ThreadID = th.ID
	if len(req.Schedule) > 0 && !tomteScheduleIsNull(req.Schedule) {
		if err := s.tomteApplySchedule(ctx, &t, th, req.Schedule); err != nil {
			rollback(&th)
			return storepkg.Tomte{}, err
		}
	}
	saved, err := s.store.UpdateTomte(t)
	if err != nil {
		if t.ScheduleID != nil {
			_, _ = s.deleteScheduledTask(s.bgContext(), *t.ScheduleID)
		}
		rollback(&th)
		return storepkg.Tomte{}, err
	}
	s.event("tomte.created", eventRefs{projectID: th.ProjectID, threadID: th.ID},
		map[string]any{"tomte_id": saved.ID, "name": saved.Name, "role": saved.Role, "autonomy_level": saved.AutonomyLevel, "access_mode": mode})
	return saved, nil
}

func (s *Server) handleUpdateTomte(w http.ResponseWriter, r *http.Request) {
	var req tomteWriteRequest
	if err := tomteDecode(w, r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	t, err := s.updateTomte(r.Context(), r.PathValue("id"), req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.tomteViewOf(t))
}

func (s *Server) updateTomte(ctx context.Context, id string, req tomteWriteRequest) (storepkg.Tomte, error) {
	tomteWriteMu.Lock()
	defer tomteWriteMu.Unlock()

	t, ok := s.store.GetTomte(id)
	if !ok {
		return storepkg.Tomte{}, errNotFound("tomte " + id)
	}
	th, ok := s.store.GetThread(t.ThreadID)
	if !ok || th.ArchivedAt != nil {
		return storepkg.Tomte{}, errConflict("tomte " + id + " has no live backing thread")
	}
	prevName, prevPreset, prevPaused := t.Name, t.LoopPreset, t.Paused
	prevSoul, prevRole, prevAutonomy := t.SoulMD, t.Role, t.AutonomyLevel
	patch := patchThreadRequest{}
	var err error

	if req.Name != nil {
		if t.Name, err = tomteSingleLine("name", *req.Name, tomteNameMax, true); err != nil {
			return storepkg.Tomte{}, err
		}
	}
	if req.Role != nil {
		if t.Role, err = tomteSingleLine("role", *req.Role, tomteRoleMax, true); err != nil {
			return storepkg.Tomte{}, err
		}
	}
	if req.LoopPreset != nil {
		if t.LoopPreset, err = tomteSingleLine("loop_preset", *req.LoopPreset, tomteLoopPresetMax, false); err != nil {
			return storepkg.Tomte{}, err
		}
	}
	if req.SoulMD != nil {
		if len(*req.SoulMD) > tomteSoulStoreMax {
			return storepkg.Tomte{}, errInvalid(fmt.Sprintf("soul_md must be at most %d bytes", tomteSoulStoreMax))
		}
		t.SoulMD = *req.SoulMD
	}
	if req.ProjectIDs != nil {
		// The backing thread stays anchored where it was created; this
		// changes the projects the Tomte is told it is responsible for.
		if t.ProjectIDs, err = s.tomteProjects(*req.ProjectIDs); err != nil {
			return storepkg.Tomte{}, err
		}
	}
	if req.AutonomyLevel != nil {
		level := strings.TrimSpace(*req.AutonomyLevel)
		mode, err := tomteAutonomyToAccessMode(level)
		if err != nil {
			return storepkg.Tomte{}, err
		}
		t.AutonomyLevel = level
		patch.AccessMode = &mode
	}
	if req.Harness != nil {
		h := strings.TrimSpace(*req.Harness)
		var probe storepkg.Thread
		if err := s.applyHarnessChoice(&probe, h); err != nil {
			return storepkg.Tomte{}, err
		}
		if probe.HarnessID != t.Harness {
			patch.HarnessID = &probe.HarnessID
			// A harness switch resets the thread to unmanaged; re-assert
			// the autonomy's access mode after it.
			if patch.AccessMode == nil {
				mode, err := tomteAutonomyToAccessMode(t.AutonomyLevel)
				if err != nil {
					return storepkg.Tomte{}, err
				}
				patch.AccessMode = &mode
			}
			// patchThread drops the backing thread's model_override when
			// switching harnesses without a replacement model; keep the
			// Tomte row in sync so a stale local model cannot stick around.
			if req.Model == nil {
				t.Model = ""
			}
			// Switching onto an external provider-backed harness drops any
			// stale local endpoint pin unless explicitly overridden.
			if !s.harnessUsesEndpoint(probe.HarnessID) && req.EndpointID == nil && t.EndpointID != nil {
				empty := ""
				patch.EndpointID = &empty
				t.EndpointID = nil
			}
		}
		t.Harness = probe.HarnessID
	}
	if req.EndpointID != nil {
		cur := ""
		if t.EndpointID != nil {
			cur = *t.EndpointID
		}
		// Re-sending the endpoint the Tomte already has is not a switch: the
		// edit form always sends it, and it must not block a rename or soul
		// edit once that endpoint has been archived.
		if raw := strings.TrimSpace(*req.EndpointID); raw == "" || raw != cur {
			ep, err := s.resolveTomteEndpoint(raw)
			if err != nil {
				return storepkg.Tomte{}, err
			}
			patch.EndpointID = &ep
			if ep == "" {
				t.EndpointID = nil
			} else {
				t.EndpointID = &ep
			}
		}
	}
	if req.Model != nil {
		m := strings.TrimSpace(*req.Model)
		patch.Model = &m
		t.Model = m
	}
	if req.Voice != nil {
		v, err := tomteSingleLine("voice", *req.Voice, tomteVoiceMax, false)
		if err != nil {
			return storepkg.Tomte{}, err
		}
		t.Voice = v
	}
	if req.Name != nil || req.Role != nil {
		title := tomteTitle(t.Name, t.Role)
		patch.Title = &title
	}
	if req.Paused != nil {
		t.Paused = *req.Paused
	}

	// Validate an incoming schedule BEFORE the thread is patched, so an
	// invalid schedule cannot leave the thread partially updated.
	if len(req.Schedule) > 0 && !tomteScheduleIsNull(req.Schedule) {
		if _, err := s.tomteSchedule(req.Schedule); err != nil {
			return storepkg.Tomte{}, err
		}
	}

	// Thread selectors first: it validates endpoint / harness / model /
	// access mode and is the step most likely to refuse.
	if patch != (patchThreadRequest{}) {
		if _, err := s.patchThread(ctx, th.ID, patch); err != nil {
			return storepkg.Tomte{}, err
		}
	}
	scheduleTouched := len(req.Schedule) > 0
	if scheduleTouched {
		if err := s.tomteApplySchedule(ctx, &t, th, req.Schedule); err != nil {
			return storepkg.Tomte{}, err
		}
	} else if t.ScheduleID != nil && (t.Name != prevName || t.LoopPreset != prevPreset) {
		// The scheduled round's prompt follows the Tomte's preset.
		prompt := tomteRoundPrompt(t)
		if _, ok := s.store.GetScheduledTask(*t.ScheduleID); ok {
			if _, _, err := s.updateScheduledTask(ctx, *t.ScheduleID, updateScheduledTaskInput{Prompt: &prompt}); err != nil {
				return storepkg.Tomte{}, err
			}
		}
	}
	if req.Paused != nil && t.Paused != prevPaused && !scheduleTouched {
		if err := s.tomteSetScheduleEnabled(ctx, t, !t.Paused); err != nil {
			return storepkg.Tomte{}, err
		}
	}
	saved, err := s.store.UpdateTomte(t)
	if err != nil {
		return storepkg.Tomte{}, err
	}
	// A changed soul / role / autonomy must not be shadowed by a resumed ACP
	// session that still carries the old instructions: drop the harness
	// session ref so the next turn starts fresh, loudly (durable event).
	if saved.SoulMD != prevSoul || saved.Role != prevRole || saved.AutonomyLevel != prevAutonomy {
		if cur, ok := s.store.GetThread(saved.ThreadID); ok {
			if cur.HarnessSessionRef != nil {
				cur.HarnessSessionRef = nil
				if err := s.store.UpdateThread(cur); err != nil {
					s.event("tomte.session_reset_failed", eventRefs{threadID: saved.ThreadID}, map[string]any{"tomte_id": saved.ID, "error": err.Error()})
				}
			}
		}
		s.event("tomte.session_reset", eventRefs{threadID: saved.ThreadID}, map[string]any{"tomte_id": saved.ID, "thread_id": saved.ThreadID})
	}
	s.event("tomte.updated", eventRefs{threadID: saved.ThreadID}, map[string]any{"tomte_id": saved.ID})
	return saved, nil
}

// tomteArchiveThread archives the backing thread with the same cleanup the
// thread archive handler performs. An already-archived thread is fine.
func (s *Server) tomteArchiveThread(ctx context.Context, threadID string) error {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return nil
	}
	if err := s.stopThreadLoop(ctx, threadID); err != nil {
		return err
	}
	if sid, live := s.runningSession(threadID); live {
		if _, err := s.stopSession(ctx, sid); err != nil {
			s.event("tomte.stop_failed", eventRefs{threadID: threadID, sessionID: sid}, map[string]any{"error": err.Error()})
		}
		wctx, cancel := context.WithTimeout(ctx, tomteStopWait)
		defer cancel()
		if err := s.loopWaitIdle(wctx, threadID, ""); err != nil {
			return errConflict("tomte thread " + threadID + " has a session that is still stopping: retry shortly")
		}
	}
	if th.ArchivedAt != nil {
		return nil
	}
	if err := s.store.ArchiveThread(threadID); err != nil {
		return err
	}
	s.cleanupArchivedThread(threadID, "thread archived")
	s.event("thread.archived", eventRefs{threadID: threadID}, map[string]any{"reason": "tomte deleted"})
	return nil
}

func (s *Server) handleDeleteTomte(w http.ResponseWriter, r *http.Request) {
	if err := s.deleteTomte(r.Context(), r.PathValue("id")); err != nil {
		mapAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteTomte stops and archives the backing thread, removes the linked
// schedule and deletes the row, under tomteWriteMu. Shared by the DELETE
// handler and the tomte_delete tool.
func (s *Server) deleteTomte(ctx context.Context, id string) error {
	tomteWriteMu.Lock()
	defer tomteWriteMu.Unlock()

	t, ok := s.store.GetTomte(id)
	if !ok {
		return errNotFound("tomte " + id)
	}
	// Stop first (a 409 here leaves the Tomte intact), then remove the
	// schedule so nothing re-fires, then archive, then the row.
	if err := s.tomteArchiveThread(ctx, t.ThreadID); err != nil {
		return err
	}
	if t.ScheduleID != nil {
		if _, err := s.deleteScheduledTask(ctx, *t.ScheduleID); err != nil {
			var nf storepkg.NotFound
			if !errors.As(err, &nf) {
				return err
			}
			s.event("tomte.schedule_missing", eventRefs{threadID: t.ThreadID}, map[string]any{"tomte_id": t.ID, "schedule_id": *t.ScheduleID})
		}
	}
	if err := s.store.DeleteTomte(t.ID); err != nil {
		return err
	}
	s.event("tomte.deleted", eventRefs{threadID: t.ThreadID}, map[string]any{"tomte_id": t.ID, "name": t.Name})
	return nil
}

func (s *Server) tomtePauseWake(w http.ResponseWriter, r *http.Request, pause bool) {
	saved, err := s.setTomtePaused(r.Context(), r.PathValue("id"), pause)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.tomteViewOf(saved))
}

// setTomtePaused pauses or wakes a Tomte under tomteWriteMu. Shared by the
// pause / wake handlers and the tomte_pause / tomte_wake tools.
func (s *Server) setTomtePaused(ctx context.Context, id string, pause bool) (storepkg.Tomte, error) {
	tomteWriteMu.Lock()
	defer tomteWriteMu.Unlock()

	t, ok := s.store.GetTomte(id)
	if !ok {
		return storepkg.Tomte{}, errNotFound("tomte " + id)
	}
	// Schedule first: if it cannot be flipped nothing has changed, and a
	// Tomte never reads paused while its schedule still fires.
	if err := s.tomteSetScheduleEnabled(ctx, t, !pause); err != nil {
		return storepkg.Tomte{}, err
	}
	t.Paused = pause
	saved, err := s.store.UpdateTomte(t)
	if err != nil {
		return storepkg.Tomte{}, err
	}
	kind := "tomte.woken"
	if pause {
		kind = "tomte.paused"
	}
	s.event(kind, eventRefs{threadID: saved.ThreadID}, map[string]any{"tomte_id": saved.ID})
	return saved, nil
}

func (s *Server) handlePauseTomte(w http.ResponseWriter, r *http.Request) {
	s.tomtePauseWake(w, r, true)
}
func (s *Server) handleWakeTomte(w http.ResponseWriter, r *http.Request) {
	s.tomtePauseWake(w, r, false)
}

type tomteRunRequest struct {
	Prompt string `json:"prompt"`
}

func (s *Server) handleRunTomte(w http.ResponseWriter, r *http.Request) {
	// Decode the body before taking the write lock (it may block on the
	// client).
	var req tomteRunRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, tomteRequestMax)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	t, ses, err := s.runTomte(r.Context(), r.PathValue("id"), req.Prompt)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"tomte": s.tomteViewOf(t), "session_id": ses.ID})
}

// runTomte starts one round on the Tomte's backing thread (prompt "" = the
// standard round prompt). It holds tomteWriteMu across the re-read, the
// paused / active checks and startTurn, so Run cannot interleave with Pause or
// Delete (a deleted or paused Tomte can never gain a live session). Lock order
// is tomteWriteMu -> hostMu/store: tomteWriteMu is only ever taken by the
// lifecycle methods in this file (HTTP handlers and the tomte_* tools), never
// inside startTurn, hostMu or the store. startTurn returns once the turn
// goroutine is launched, so the hold is brief.
func (s *Server) runTomte(ctx context.Context, id, prompt string) (storepkg.Tomte, Session, error) {
	tomteWriteMu.Lock()
	defer tomteWriteMu.Unlock()
	t, ok := s.store.GetTomte(id)
	if !ok {
		return storepkg.Tomte{}, Session{}, errNotFound("tomte " + id)
	}
	if t.Paused {
		return storepkg.Tomte{}, Session{}, errConflict("tomte is paused: wake before running")
	}
	key := s.serverID + ":" + t.ID
	if _, loaded := tomteStarts.LoadOrStore(key, struct{}{}); loaded {
		return storepkg.Tomte{}, Session{}, errConflict("tomte " + t.ID + " is already starting a round")
	}
	defer tomteStarts.Delete(key)

	if sid, live := s.runningSession(t.ThreadID); live {
		return storepkg.Tomte{}, Session{}, errConflict("tomte " + t.ID + " already has a running session " + sid)
	}
	if runs, err := s.store.ListLoopRuns(t.ThreadID, 0); err == nil {
		for _, run := range runs {
			if tomteLoopActive(run.Status) {
				return storepkg.Tomte{}, Session{}, errConflict("tomte " + t.ID + " already has an active loop " + run.ID)
			}
		}
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt = tomteRoundPrompt(t)
	}
	// The soul prefix is NOT prepended here: it is injected once, for every
	// turn on a Tomte's thread, at the turn launch (tomtePromptPrefix), so a
	// scheduled round, a Run and an operator message all get the same
	// context and the transcript carries only what was asked.
	ses, err := s.startTurn(ctx, t.ThreadID, prompt, "", "", nil)
	if err != nil {
		return storepkg.Tomte{}, Session{}, err
	}
	s.event("tomte.run_started", eventRefs{threadID: t.ThreadID, sessionID: ses.ID}, map[string]any{"tomte_id": t.ID})
	return t, ses, nil
}

type tomteEscalateRequest struct {
	ProjectID string `json:"project_id"`
	Title     string `json:"title"`
	Note      string `json:"note"`
}

// tomteEscalationBrief is the evidence-rich first message of an escalation
// thread: who is escalating, what the server recorded (mood, chip, holds,
// questions, recent journal) and the operator's note.
func (s *Server) tomteEscalationBrief(t storepkg.Tomte, note string) string {
	snap := s.computeTomteMood(t)
	var b strings.Builder
	fmt.Fprintf(&b, "Escalation from %s — %s.\n\n", t.Name, t.Role)
	fmt.Fprintf(&b, "State (server-recorded): %s [%s]\n", snap.Mood, snap.EvidenceChip)
	fmt.Fprintf(&b, "Pending holds: %d · pending questions: %d\n", snap.PendingHolds, snap.PendingQuestions)
	fmt.Fprintf(&b, "Source thread: %s\n", t.ThreadID)
	if n := strings.TrimSpace(note); n != "" {
		fmt.Fprintf(&b, "\nOperator note:\n%s\n", n)
	}
	for _, rec := range s.store.ListDecisions(t.ThreadID) {
		if rec.Status == statusPending {
			fmt.Fprintf(&b, "\nHeld step: %s — %s", rec.Tool, tomteExcerpt(rec.Reason, 160))
		}
	}
	journal := s.tomteJournal(t, 5)
	if len(journal) > 0 {
		b.WriteString("\n\nRecent journal (newest first):\n")
		for _, e := range journal {
			fmt.Fprintf(&b, "- [%s] %s — %s", e.Kind, e.Title, e.Status)
			if e.EvidenceChip != "" {
				fmt.Fprintf(&b, " (%s)", e.EvidenceChip)
			}
			if e.Summary != "" {
				fmt.Fprintf(&b, ": %s", tomteExcerpt(e.Summary, 160))
			}
			b.WriteString("\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func (s *Server) handleEscalateTomte(w http.ResponseWriter, r *http.Request) {
	t, ok := s.store.GetTomte(r.PathValue("id"))
	if !ok {
		mapAPIError(w, errNotFound("tomte "+r.PathValue("id")))
		return
	}
	var req tomteEscalateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, tomteRequestMax)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	projectID := strings.TrimSpace(req.ProjectID)
	if projectID == "" && len(t.ProjectIDs) > 0 {
		projectID = t.ProjectIDs[0]
	}
	if projectID == "" {
		mapAPIError(w, errInvalid("project_id is required: this tomte has no assigned project"))
		return
	}
	if projectID == storepkg.ChatScratchProjectID {
		mapAPIError(w, errInvalid("cannot escalate into "+storepkg.ChatScratchProjectID))
		return
	}
	proj, ok := s.store.GetProject(projectID)
	if !ok {
		mapAPIError(w, errNotFound("project "+projectID))
		return
	}
	if proj.ArchivedAt != nil {
		mapAPIError(w, errConflict("project "+projectID+" is archived: escalate into a live project"))
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = tomteTitle(t.Name+": escalation", "")
	}
	title, err := validThreadTitle(title)
	if err != nil {
		mapAPIError(w, err)
		return
	}

	th, err := s.createThread(r.Context(), proj.ID, createThreadRequest{Title: title})
	if err != nil {
		mapAPIError(w, err)
		return
	}
	src := t.ThreadID
	th.SourceThreadID = &src
	th.Kind = storepkg.ThreadKindProject
	if err := s.store.UpdateThread(th); err != nil {
		s.rollbackThread(th.ID)
		mapAPIError(w, err)
		return
	}
	// The brief is a durable user message on a seed turn, so it is the first
	// thing the transcript shows and part of the history the next turn sees.
	brief := s.tomteEscalationBrief(t, req.Note)
	endpoint := ""
	if th.EndpointID != nil {
		endpoint = *th.EndpointID
	}
	turn, err := s.store.CreateTurn(storepkg.Turn{ThreadID: th.ID, EndpointID: endpoint, AccessMode: th.AccessMode, State: "finished"})
	if err == nil {
		fin := nowRFC3339()
		turn.FinishedAt = &fin
		if err = s.store.UpdateTurn(turn); err == nil {
			err = s.recordTurnUserMessage(th.ID, turn.ID, brief, nil)
		}
	}
	if err != nil {
		// No half-escalated thread: the seed is the point of the call.
		if turn.ID != "" {
			s.rollbackTurn(th.ID, turn.ID)
		}
		s.rollbackThread(th.ID)
		mapAPIError(w, err)
		return
	}
	s.event("tomte.escalated", eventRefs{projectID: proj.ID, threadID: t.ThreadID},
		map[string]any{"tomte_id": t.ID, "target_thread_id": th.ID, "target_project_id": proj.ID})
	created, _ := s.store.GetThread(th.ID)
	writeJSON(w, http.StatusCreated, map[string]any{
		"thread": s.annotateThread(created), "project_id": proj.ID, "url_hash": "#thread/" + th.ID,
	})
}
