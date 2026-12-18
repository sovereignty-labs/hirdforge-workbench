package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// --- Task 9.3: the thread is the conversation (turns API) -------------------
//
// The thread is the unit: one operator prompt is one turn, and a turn is one
// in-process session that executes it. The thread's selectors (endpoint,
// model, effort, access) are snapshotted onto the turn at send time — a
// later PATCH changes the NEXT turn, never a running one. The transcript is
// durable (the messages table); tool activity is not a message row — it
// stays on the WS stream and the durable event log (scoped to the turn's
// session), so a reload rebuilds the turn's tool lines from the log, not
// the 512-frame ring.

type postMessageRequest struct {
	Text          string   `json:"text"`
	AttachmentIDs []string `json:"attachment_ids"`
	// P19 (D49): optional "steer" (default while running) or "queue" (editable next turn).
	Mode string `json:"mode,omitempty"`
	// VoiceCall (Wave 2B): the operator spoke this text through an active
	// voice call. The stored message stays the exact spoken transcript; the
	// brevity hint rides the runtime prompt only (voice_hint.go).
	VoiceCall bool `json:"voice_call,omitempty"`
}

// handlePostMessage serves POST /api/v1/threads/{id}/messages → 202 (the
// turn's session runs asynchronously; its progress is the WS stream, as
// today). Empty text with no attachments is 400; archived / no-worktree is
// 409 as today. A text follow-up while a turn is running is queued (202
// {"queued":true}) and injected before the next model call. Attachments
// still start a turn.
func (s *Server) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	var req postMessageRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	// Resource guards before body validation (the same order the upload
	// endpoint keeps): an archived thread is a conflict regardless of
	// whether the body's attachment ids are real.
	threadID := r.PathValue("id")
	th, ok := s.store.GetThread(threadID)
	if !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	if th.ArchivedAt != nil {
		mapAPIError(w, errConflict("thread "+threadID+" is archived: no new turns"))
		return
	}
	// The attachment ids are this thread's uploads (Task 9.5): an id that
	// is not one is a loud 400 naming it, never a silently dropped
	// reference.
	var atts []attachmentMeta
	if len(req.AttachmentIDs) > 0 {
		var err error
		atts, err = s.resolveAttachments(threadID, req.AttachmentIDs)
		if err != nil {
			mapAPIError(w, err)
			return
		}
	}
	if strings.TrimSpace(req.Text) == "" && len(atts) == 0 {
		mapAPIError(w, errInvalid("text is required unless attachments are sent"))
		return
	}
	// Text only. An attachment still starts a turn (and 409s if one is
	// already running) — the queue is the next prompt, not a file upload.
	queueMode := strings.TrimSpace(req.Mode)
	if queueMode == "" {
		queueMode = storepkg.QueueModeSteer
	}
	if queueMode != storepkg.QueueModeSteer && queueMode != storepkg.QueueModeQueue {
		mapAPIError(w, errInvalid("mode must be 'steer' or 'queue'"))
		return
	}
	opID := s.requestOperatorID(r)
	if len(atts) == 0 {
		if qm, ok := s.tryEnqueueWithMode(threadID, req.Text, queueMode, opID); ok {
			markVoiceCallQueued(s, qm, req.VoiceCall, threadID)
			writeJSON(w, http.StatusAccepted, map[string]any{"queued": true, "status": "running", "queue_item": qm})
			return
		}
		// Closing / stopping race: if a previous turn already closed its host
		// (host.done or host.stopped) so tryEnqueueWithMode declined, wait
		// briefly for finishSession + settle before starting the next turn
		// instead of falling into startTurn and returning a spurious 409.
		if host := s.liveHost(threadID); host != nil && !host.isActive() && host.settled != nil {
			timer := time.NewTimer(10 * time.Second)
			select {
			case <-host.settled:
				timer.Stop()
			case <-r.Context().Done():
				timer.Stop()
				mapAPIError(w, errConflict("request cancelled while previous turn was finishing"))
				return
			case <-timer.C:
			}
			// A follow-up turn may have claimed the slot immediately after
			// settle; enqueue onto it instead of returning 409.
			if qm, ok := s.tryEnqueueWithMode(threadID, req.Text, queueMode, opID); ok {
				markVoiceCallQueued(s, qm, req.VoiceCall, threadID)
				writeJSON(w, http.StatusAccepted, map[string]any{"queued": true, "status": "running", "queue_item": qm})
				return
			}
		}
	}
	ses, err := s.startTurn(withOperatorID(withVoiceCall(r.Context(), req.VoiceCall), opID), threadID, req.Text, "", "", atts)
	if err != nil {
		// Concurrent-start race: if two text-only POST /messages raced through
		// resolveModel() and the other won launchSession(), enqueue this text
		// onto the now-running turn rather than returning a spurious 409.
		var ce errConflict
		if len(atts) == 0 && errors.As(err, &ce) && strings.Contains(string(ce), "already has a running") {
			if qm, ok := s.tryEnqueueWithMode(threadID, req.Text, queueMode, opID); ok {
				markVoiceCallQueued(s, qm, req.VoiceCall, threadID)
				writeJSON(w, http.StatusAccepted, map[string]any{"queued": true, "status": "running", "queue_item": qm})
				return
			}
		}
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ses)
}

type patchThreadRequest struct {
	EndpointID *string `json:"endpoint_id"`
	Model      *string `json:"model"`
	Effort     *string `json:"effort"`
	AccessMode *string `json:"access_mode"`
	// BaseBranch is the branch update-from-base and merge-to-base use.
	// The worktree stays on its own branch; this does not check out.
	BaseBranch *string `json:"base_branch"`
	// Title renames the thread. Not a selector: it applies at once and is
	// recorded as thread.renamed.
	Title *string `json:"title"`
	// HarnessID switches the thread's harness, only before its first turn
	// (a harness's memory of the conversation cannot move to another).
	HarnessID *string `json:"harness_id"`
	// Pinned floats the thread first in its kind's listing (four modes).
	// Applies at once and is announced as thread.updated.
	Pinned *bool `json:"pinned,omitempty"`
}

// handlePatchThread serves PATCH /api/v1/threads/{id}: the thread's
// selectors for the NEXT turn. A running turn is unaffected (its snapshot
// was taken at start); the change applies to the next prompt. Unknown
// endpoint/model/access_mode is 400 naming the allowed list — never a
// silent fallback.
func (s *Server) handlePatchThread(w http.ResponseWriter, r *http.Request) {
	var req patchThreadRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	th, err := s.patchThread(r.Context(), r.PathValue("id"), req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.annotateThread(th))
}

func (s *Server) patchThread(ctx context.Context, threadID string, req patchThreadRequest) (Thread, error) {
	var (
		th         Thread
		pinChanged bool
		renamed    bool
	)
	// Serialize the ENTIRE GetThread -> validate/mutate -> (policyGen++ &
	// revoke active leases if policy changed) -> UpdateThread read-modify-write
	// under policyMu.Lock() so a concurrent non-policy PATCH (e.g. title-only
	// rename) can NEVER overwrite a committed access_mode/harness_id change.
	// Lease revocation and thread events are emitted strictly AFTER unlock.
	if err := s.withThreadWrite(threadID, "policy_changed", func(revokePolicy func()) error {
		cur, ok := s.store.GetThread(threadID)
		if !ok {
			return errNotFound("thread " + threadID)
		}
		if cur.ArchivedAt != nil {
			return errConflict("thread " + threadID + " is archived: no selector changes")
		}
		prevAccessMode := cur.AccessMode
		prevHarnessID := cur.HarnessID
		if req.EndpointID != nil {
			id := strings.TrimSpace(*req.EndpointID)
			if id == "" {
				cur.EndpointID = nil
			} else if _, ok := s.store.GetEndpoint(id); ok {
				cur.EndpointID = &id
			} else {
				return errInvalid("unknown endpoint " + id + ": " + s.knownEndpoints())
			}
		}
		// Harness before model. One PATCH may switch onto OpenCode and name a
		// Go or Zen model; the model is checked against the harness it will
		// run on.
		if req.HarnessID != nil {
			id := strings.TrimSpace(*req.HarnessID)
			if id == "" {
				id = harness.NativeID
			}
			if id != cur.HarnessID {
				if len(s.store.ListTurns(threadID)) > 0 {
					return errConflict("thread " + threadID + " already has turns on " + cur.HarnessID + ": start a new thread to use another harness")
				}
				if err := s.applyHarnessChoice(&cur, id); err != nil {
					return err
				}
				cur.HarnessSessionRef = nil
				// A model chosen for another harness (e.g. gemini-4-neon or
				// opencode/...) does not transfer across harnesses; drop it
				// unless this PATCH explicitly sets a replacement model.
				if req.Model == nil {
					cur.ModelOverride = nil
				}
			}
		}
		if req.Model != nil {
			m := strings.TrimSpace(*req.Model)
			if m == "" {
				cur.ModelOverride = nil
			} else {
				// The model is validated against the thread's endpoint AFTER
				// this PATCH's endpoint change (the next turn's selectors).
				// The resolution is only needed when the env model list is
				// empty (the probe is the list then) — and never for a
				// provider-backed harness, which routes no endpoint at all.
				var ep *resolvedEndpoint
				if len(s.cfg.Models) == 0 && s.harnessUsesEndpoint(cur.HarnessID) {
					res, err := s.resolveEndpointForThread(cur)
					if err != nil {
						return err
					}
					ep = &res
				}
				if err := s.acceptModel(ctx, m, cur, ep); err != nil {
					return err
				}
				cur.ModelOverride = &m
			}
		}
		if req.Effort != nil {
			e := strings.TrimSpace(*req.Effort)
			if e == "" {
				cur.Effort = nil
			} else {
				cur.Effort = &e
			}
		}
		if req.AccessMode != nil {
			m := strings.TrimSpace(*req.AccessMode)
			if m != modeUnmanaged && m != modeStandard && m != modeManaged {
				return errInvalid("access_mode must be one of unmanaged, standard, managed")
			}
			if !s.pluginModeAllowed(cur.HarnessID, m) {
				return errNeedsSandbox(cur.HarnessID, m)
			}
			cur.AccessMode = m
		}
		if req.BaseBranch != nil {
			b := strings.TrimSpace(*req.BaseBranch)
			if !validGitBranch(b) {
				return errInvalid("base_branch must be a local branch name")
			}
			if cur.WorktreePath == "" {
				return errConflict("thread " + threadID + " has no worktree: no base branch to set")
			}
			if err := runGit(ctx, cur.WorktreePath, "show-ref", "--verify", "--quiet", "refs/heads/"+b); err != nil {
				return errInvalid("unknown branch " + b)
			}
			cur.BaseBranch = b
		}
		if req.Pinned != nil {
			pinChanged = *req.Pinned != cur.Pinned
			cur.Pinned = *req.Pinned
		}
		if req.Title != nil {
			t, err := validThreadTitle(*req.Title)
			if err != nil {
				return err
			}
			renamed = t != cur.Title
			cur.Title = t
		}
		if cur.AccessMode != prevAccessMode || cur.HarnessID != prevHarnessID {
			revokePolicy()
		}
		if err := s.store.UpdateThread(cur); err != nil {
			return err
		}
		th = cur
		return nil
	}); err != nil {
		return Thread{}, err
	}
	if renamed {
		s.event("thread.renamed", eventRefs{threadID: th.ID}, map[string]any{"title": th.Title, "source": "operator"})
	}
	if pinChanged {
		s.event("thread.updated", eventRefs{threadID: th.ID}, map[string]any{"pinned": th.Pinned, "source": "operator"})
	}
	payload := map[string]any{"access_mode": th.AccessMode}
	if th.EndpointID != nil {
		payload["endpoint_id"] = *th.EndpointID
	}
	if th.ModelOverride != nil {
		payload["model"] = *th.ModelOverride
	}
	if th.Effort != nil {
		payload["effort"] = *th.Effort
	}
	if req.BaseBranch != nil {
		payload["base_branch"] = th.BaseBranch
	}
	s.event("thread.selectors_updated", eventRefs{threadID: th.ID}, payload)
	return th, nil
}

// knownEndpoints renders the allowed list for an unknown endpoint_id (the
// 400 names the list, never a silent fallback).
func (s *Server) knownEndpoints() string {
	eps := s.store.ListEndpoints()
	if len(eps) == 0 {
		return "no endpoints are configured"
	}
	ids := make([]string, 0, len(eps))
	for _, e := range eps {
		ids = append(ids, e.ID)
	}
	return "known endpoints: " + strings.Join(ids, ", ")
}

// handleListMessages serves GET /api/v1/threads/{id}/messages: the durable
// transcript in order, with the turn metadata a reload needs to render the
// chat (selectors, state) and each turn's tool lines rebuilt from the
// durable event log (bounded to the turn's session).
func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	th, ok := s.store.GetThread(id)
	if !ok {
		mapAPIError(w, errNotFound("thread "+id))
		return
	}
	writeJSONCompressed(w, r, http.StatusOK, s.messagesView(th))
}

const (
	messageOriginOperator = "operator"
	messageOriginRound    = "round"
	messageOriginPRWake   = "pr_wake"
	messageOriginSubWake  = "subagent_wake"
	messageOriginLoop     = "loop"

	tomteRoundPromptPrefix = "Begin your round."
	prMonitorWakePrefix    = "[PR Monitor Wake]"
	subagentWakePrefix     = "[Subagent Wake]"
)

// classifyMessageOrigin derives a message's read-time origin from deterministic
// server markers (no DB column needed):
//  1. "[PR Monitor Wake]" prefix -> "pr_wake"
//  2. "[Subagent Wake]" prefix -> "subagent_wake"
//  3. "Begin your round." prefix -> "round"
//  4. First user message of a turn started by tomte.run_started -> "round"
//  5. First user message of a turn inside a loop run window -> "loop"
//  6. Otherwise -> "operator"
func classifyMessageOrigin(text string, firstOfTurn bool, turnOrigin string) string {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, prMonitorWakePrefix) {
		return messageOriginPRWake
	}
	if strings.HasPrefix(trimmed, subagentWakePrefix) {
		return messageOriginSubWake
	}
	if strings.HasPrefix(trimmed, tomteRoundPromptPrefix) {
		return messageOriginRound
	}
	if firstOfTurn {
		switch turnOrigin {
		case messageOriginRound, messageOriginLoop, messageOriginPRWake, messageOriginSubWake:
			return turnOrigin
		}
	}
	return messageOriginOperator
}

func parseRFC3339Time(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC(), true
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts.UTC(), true
	}
	return time.Time{}, false
}

func turnInLoopWindow(startedAt string, runs []storepkg.LoopRun) bool {
	ts, ok := parseRFC3339Time(startedAt)
	if !ok {
		return false
	}
	for _, run := range runs {
		startRaw := run.CreatedAt
		if run.StartedAt != nil && strings.TrimSpace(*run.StartedAt) != "" {
			startRaw = *run.StartedAt
		}
		start, ok := parseRFC3339Time(startRaw)
		if !ok || ts.Before(start) {
			continue
		}
		if run.FinishedAt != nil && strings.TrimSpace(*run.FinishedAt) != "" {
			end, ok := parseRFC3339Time(*run.FinishedAt)
			if ok && ts.After(end) {
				continue
			}
		}
		return true
	}
	return false
}

type messageView struct {
	ID          string           `json:"id"`
	TurnID      string           `json:"turn_id"`
	Role        string           `json:"role"`
	Text        string           `json:"text"`
	Attachments []map[string]any `json:"attachments"`
	CreatedAt   string           `json:"created_at"`
	Origin      string           `json:"origin,omitempty"`
}

type turnView struct {
	ID         string  `json:"id"`
	SessionID  *string `json:"session_id"`
	EndpointID string  `json:"endpoint_id"`
	Model      string  `json:"model"`
	Effort     *string `json:"effort"`
	AccessMode string  `json:"access_mode"`
	State      string  `json:"state"`
	StartedAt  string  `json:"started_at"`
	FinishedAt *string `json:"finished_at"`
	Origin     string  `json:"origin,omitempty"`
	// What ran the turn (D40); nil on turns before schema v5.
	HarnessID      *string        `json:"harness_id"`
	HarnessVersion *string        `json:"harness_version"`
	StopReason     *string        `json:"stop_reason"`
	ToolLines      []toolLineView `json:"tool_lines"`
	// max_tool_rounds is the tool loop's round budget that applied to this
	// turn: the turn's own turn.ended_abnormally event carries it when one
	// was recorded (so an old turn keeps the cap it actually ran under),
	// otherwise the server's resolved configuration. tool_rounds_used is
	// filled only on a turn cut off by that cap — reaching it is what ended
	// the turn, so the rounds spent equal the budget. Together they render
	// the UI's MaxTurns badge, e.g. MaxTurns (100/100).
	MaxToolRounds  int `json:"max_tool_rounds,omitempty"`
	ToolRoundsUsed int `json:"tool_rounds_used,omitempty"`
	// Thought is the harness's reasoning, folded in the UI. It is not part
	// of the assistant message. Plan is the latest checklist the harness sent.
	Thought string              `json:"thought,omitempty"`
	Plan    []harness.PlanEntry `json:"plan,omitempty"`
	// Error is the session error message on failed turns; AuthExpired is true
	// when a re-authable plugin harness failed due to expired/missing auth.
	Error       *string               `json:"error,omitempty"`
	AuthExpired bool                  `json:"auth_expired,omitempty"`
	Receipt     *storepkg.TurnReceipt `json:"receipt,omitempty"`
}

type toolLineView struct {
	TS      string          `json:"ts"`
	Kind    string          `json:"kind"` // tool_start | tool_end
	Payload json.RawMessage `json:"payload"`
}

type messagesResponse struct {
	ThreadID     string        `json:"thread_id"`
	Messages     []messageView `json:"messages"`
	Turns        []turnView    `json:"turns"`
	WorktreeHead string        `json:"worktree_head,omitempty"`
}

func (s *Server) messagesView(th Thread) messagesResponse {
	out := messagesResponse{ThreadID: th.ID, Messages: []messageView{}, Turns: []turnView{}}
	turns := s.store.ListTurns(th.ID)
	loopRuns, _ := s.store.ListLoopRuns(th.ID, 200)
	sessionIDs := make([]string, 0, len(turns))
	latestFinishedByHarness := map[string]int{}
	for i, t := range turns {
		if t.SessionID != nil {
			sessionIDs = append(sessionIDs, *t.SessionID)
		}
		if t.State != "finished" {
			continue
		}
		hid := th.HarnessID
		if t.HarnessID != nil && *t.HarnessID != "" {
			hid = *t.HarnessID
		}
		if hid != "" {
			latestFinishedByHarness[hid] = i
		}
	}
	eventsBySession := s.store.ListEventsBySessions(sessionIDs, nil)
	turnBaseOrigin := make(map[string]string, len(turns))
	for i, t := range turns {
		v := turnView{
			ID: t.ID, SessionID: t.SessionID, EndpointID: t.EndpointID, Model: t.Model,
			Effort: t.Effort, AccessMode: t.AccessMode, State: t.State,
			StartedAt: t.StartedAt, FinishedAt: t.FinishedAt, ToolLines: []toolLineView{},
			HarnessID: t.HarnessID, HarnessVersion: t.HarnessVersion, StopReason: t.StopReason,
		}
		var sawTomteRunStarted bool
		if t.SessionID != nil {
			var thought strings.Builder
			var sawPlan bool
			var maxSessionEventID int64
			for _, e := range eventsBySession[*t.SessionID] {
				if e.ID > maxSessionEventID {
					maxSessionEventID = e.ID
				}
				switch e.Kind {
				case "tool_start", "tool_end":
					v.ToolLines = append(v.ToolLines, toolLineView{TS: e.TS, Kind: e.Kind, Payload: e.Payload})
				case "thought":
					var body struct {
						Text string `json:"text"`
					}
					if json.Unmarshal(e.Payload, &body) == nil {
						thought.WriteString(body.Text)
					}
				case "plan":
					var body struct {
						Entries []harness.PlanEntry `json:"entries"`
					}
					if json.Unmarshal(e.Payload, &body) == nil {
						v.Plan = body.Entries
						sawPlan = true
					}
				case "turn.ended_abnormally":
					// The cap as it applied to this turn, recorded at the
					// time it ended it — not the server's current setting.
					var body struct {
						MaxRounds int `json:"max_rounds"`
					}
					if json.Unmarshal(e.Payload, &body) == nil && body.MaxRounds > 0 {
						v.MaxToolRounds = body.MaxRounds
					}
				case "tomte.run_started":
					sawTomteRunStarted = true
				case "turn.receipt":
					var r storepkg.TurnReceipt
					if json.Unmarshal(e.Payload, &r) == nil {
						if r.Files == nil {
							r.Files = []storepkg.TurnReceiptFile{}
						}
						v.Receipt = &r
					}
				}
			}
			v.Thought = thought.String()
			if !sawPlan {
				v.Plan = nil
			}
			// A turn cut off by the round cap spent exactly the cap —
			// reaching it is what ended the turn — so the badge can print
			// the pair (used/cap) without a per-turn counter column.
			if t.StopReason != nil && *t.StopReason == agent.TerminationMaxTurns.String() {
				if v.MaxToolRounds <= 0 {
					v.MaxToolRounds = s.cfg.MaxToolRounds
				}
				v.ToolRoundsUsed = v.MaxToolRounds
			}
			if t.State == "error" {
				if ses, ok := s.store.GetSession(*t.SessionID); ok && ses.Error != nil && strings.TrimSpace(*ses.Error) != "" {
					v.Error = ses.Error
					hid := th.HarnessID
					if t.HarnessID != nil && *t.HarnessID != "" {
						hid = *t.HarnessID
					}
					if isHarnessAuthError(hid, *ses.Error) {
						superseded := false
						if latestFin, ok := latestFinishedByHarness[hid]; ok && latestFin > i {
							superseded = true
						} else {
							failedAt := parseTurnFailureTime(ses.FinishedAt, t.FinishedAt, ses.StartedAt, t.StartedAt)
							superseded = s.harnessAuthSuperseded(hid, maxSessionEventID, failedAt)
						}
						v.AuthExpired = !superseded
					}
				}
			}
		}
		if sawTomteRunStarted {
			turnBaseOrigin[t.ID] = messageOriginRound
		} else if turnInLoopWindow(t.StartedAt, loopRuns) {
			turnBaseOrigin[t.ID] = messageOriginLoop
		}
		out.Turns = append(out.Turns, v)
	}
	seenUserByTurn := map[string]bool{}
	firstUserOriginByTurn := map[string]string{}
	lastUserOriginByTurn := map[string]string{}
	for _, m := range s.store.ListMessages(th.ID) {
		v := messageView{ID: m.ID, TurnID: m.TurnID, Role: m.Role, Text: m.Text, CreatedAt: m.CreatedAt}
		if m.AttachmentsJSON != nil {
			var atts []map[string]any
			if err := json.Unmarshal([]byte(*m.AttachmentsJSON), &atts); err == nil {
				v.Attachments = atts
			}
		}
		if m.Role == "user" {
			firstOfTurn := !seenUserByTurn[m.TurnID]
			seenUserByTurn[m.TurnID] = true
			origin := classifyMessageOrigin(m.Text, firstOfTurn, turnBaseOrigin[m.TurnID])
			v.Origin = origin
			if firstOfTurn {
				firstUserOriginByTurn[m.TurnID] = origin
			}
			lastUserOriginByTurn[m.TurnID] = origin
		} else {
			if orig := lastUserOriginByTurn[m.TurnID]; orig != "" {
				v.Origin = orig
			} else if orig := turnBaseOrigin[m.TurnID]; orig != "" {
				v.Origin = orig
			} else {
				v.Origin = messageOriginOperator
			}
		}
		out.Messages = append(out.Messages, v)
	}
	hasReceipt := false
	for i := range out.Turns {
		tid := out.Turns[i].ID
		if orig := firstUserOriginByTurn[tid]; orig != "" {
			out.Turns[i].Origin = orig
		} else if orig := turnBaseOrigin[tid]; orig != "" {
			out.Turns[i].Origin = orig
		} else {
			out.Turns[i].Origin = messageOriginOperator
		}
		if out.Turns[i].Receipt != nil && out.Turns[i].Receipt.WorktreeHead != "" {
			hasReceipt = true
		}
	}
	if hasReceipt && th.WorktreePath != "" {
		out.WorktreeHead = captureWorktreeRevision(context.Background(), th.WorktreePath)
	}
	return out
}

func parseTurnFailureTime(sesFin, turnFin *string, sesStart, turnStart string) time.Time {
	candidates := []string{sesStart, turnStart}
	if turnFin != nil && *turnFin != "" {
		candidates = append([]string{*turnFin}, candidates...)
	}
	if sesFin != nil && *sesFin != "" {
		candidates = append([]string{*sesFin}, candidates...)
	}
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return ts.UTC()
		}
		if ts, err := time.Parse(time.RFC3339, raw); err == nil {
			return ts.UTC()
		}
	}
	return time.Time{}
}

// --- the one launch path ------------------------------------------------------

// startTurn is the one launch path for a conversation turn (Task 9.3):
// snapshot the thread's selectors onto a turn row, record the user message
// (with any attachment references — Task 9.5), and launch the in-process
// session with the prior transcript as history. The legacy session start is
// this same path with the request's model_override/mode riding as overrides
// (the compatibility alias — one behavior, not two). Child sessions do not
// come through here (they carry no turn).
func (s *Server) startTurn(ctx context.Context, threadID, text, modelOverride, modeOverride string, atts []attachmentMeta) (Session, error) {
	if strings.TrimSpace(text) == "" && len(atts) == 0 {
		return Session{}, errInvalid("text is required unless attachments are sent")
	}
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return Session{}, errNotFound("thread " + threadID)
	}
	if th.ArchivedAt != nil {
		return Session{}, errConflict("thread " + threadID + " is archived: no new turns")
	}
	if th.WorktreePath == "" {
		return Session{}, errConflict("thread " + threadID + " has no worktree (non-git project): no turns")
	}
	// Access mode: the request's override (the legacy session-start field)
	// or the thread's selector. Unknown is a loud 400, never a fallback.
	mode := strings.TrimSpace(modeOverride)
	if mode == "" {
		mode = th.AccessMode
	}
	if mode != modeUnmanaged && mode != modeStandard && mode != modeManaged {
		return Session{}, errInvalid("mode must be one of unmanaged, standard, managed")
	}
	// The harness the turn actually runs on: a per-turn override (cross-model
	// loop review) wins over the thread's own; the thread row is untouched.
	harnessID := th.HarnessID
	if ov := turnOverrideFrom(ctx); ov.harness != "" {
		harnessID = ov.harness
	}
	if harnessID == "" {
		harnessID = harness.NativeID
	}
	// D40.4, enforced at the turn too: standard and managed need the sandbox.
	if !s.pluginModeAllowed(harnessID, mode) {
		return Session{}, errNeedsSandbox(harnessID, mode)
	}
	// The endpoint first (Task 9.4): the model's allowed list is the
	// endpoint's probe when the env model list is empty, and the turn
	// snapshots the endpoint's id. A provider-backed harness (Antigravity,
	// Claude Code) talks to its own API and routes no endpoint at all — an
	// endpoint-less fresh install must not 400 that chat.
	var ep resolvedEndpoint
	var err error
	if s.harnessUsesEndpoint(harnessID) {
		ep, err = s.resolveEndpointForThread(th)
		if err != nil {
			return Session{}, err
		}
	}
	model, err := s.resolveModel(ctx, modelOverride, th, &ep)
	if err != nil {
		return Session{}, err
	}
	// One running turn per thread (the same guard as today's one running
	// session): 409 naming the running turn.
	if turnID, sid, live := s.runningTurn(threadID); live {
		if turnID != "" {
			return Session{}, errConflict("thread " + threadID + " already has a running turn " + turnID + " (session " + sid + ")")
		}
		return Session{}, errConflict("thread " + threadID + " already has a running session " + sid)
	}

	// Snapshot the thread's selectors onto the turn (Task 9.3): the turn
	// carries what the loop runs with; a later PATCH cannot reach it. The
	// endpoint id is the resolved row's id ("" for the env-implicit
	// endpoint — tests and pre-migration servers).
	effort := ""
	if th.Effort != nil {
		effort = *th.Effort
	}
	turn, err := s.store.CreateTurn(storepkg.Turn{
		ThreadID:   threadID,
		EndpointID: ep.ID,
		Model:      model,
		Effort:     th.Effort,
		AccessMode: mode,
		State:      "running",
		HarnessID:  &harnessID,
	})
	if err != nil {
		return Session{}, err
	}
	s.autoTitleThread(threadID, text)
	// The prior transcript is the loop's history: turn N sees turns 1..N-1
	// (read BEFORE the new user message is recorded — the processor appends
	// the prompt itself).
	history := s.historyForThread(threadID)
	if err := s.recordTurnUserMessage(threadID, turn.ID, text, atts); err != nil {
		s.rollbackTurn(threadID, turn.ID)
		return Session{}, err
	}

	// Pack slash-command expansion (P6.1): the persisted user message and the
	// title keep the operator's concise prompt; the model turn receives the
	// skill body + args. Turns carrying a harness override, and turns whose
	// text is registered under a pending harness (loop / review-harness
	// prompts), are never expanded. Automation-originated turns are NOT
	// exempt: a leading "/command" in their prompt expands like an
	// operator's (the skill.pack_invoked event is the audit trail).
	task := text
	var invokedSkill *packSkillRef
	if turnOverrideFrom(ctx).harness == "" {
		if _, pending := pendingTurnHarness.Load(pendingHarnessKey{threadID, text}); !pending {
			task, invokedSkill = s.expandPackSlashCommand(s.resolveProjectPath(threadID), text)
		}
	}
	// Session.Task stays the operator's concise input (never the expanded
	// skill body); the expansion rides turnEnv.prompt to the model only.
	envPrompt := text
	if task != text {
		envPrompt = task
	}
	// Wave 2B (voice call): the model learns it is answering a live voice
	// call through the runtime prompt; the stored user message (recorded
	// above) and Session.Task keep the exact spoken transcript.
	voice := voiceCallFrom(ctx)
	if voice {
		envPrompt = voicePrompt(envPrompt)
	}
	ses := Session{ThreadID: threadID, Status: "running", Task: text, Model: model, Mode: mode}
	origin := automationOriginFrom(ctx)
	created, err := s.launchSession(threadID, ses, turn.ID, history, turnEnv{
		endpoint:   ep,
		effort:     effort,
		origin:     origin,
		prompt:     envPrompt,
		voiceCall:  voice,
		operatorID: s.resolveSessionOperatorID(ctx, origin),
		harnessID:  harnessID,
	})
	if err != nil {
		// The launch's guards (worktree deleted, a racing turn) fired after
		// the turn + user message were recorded: roll both back — a failed
		// start leaves no transcript residue.
		s.rollbackTurn(threadID, turn.ID)
		return Session{}, err
	}
	if voice {
		// Flag the running turn's session so a voice_call steer enqueued onto
		// it carries the hint (Wave 2B).
		s.voiceCalls.set(created.ID)
	}
	// Link the turn to its session (the reload's tool-line scope).
	if err := s.store.SetTurnSession(turn.ID, created.ID); err != nil {
		s.event("turn.update_failed", eventRefs{threadID: threadID, sessionID: created.ID},
			map[string]any{"error": err.Error()})
	}
	if invokedSkill != nil {
		payload := map[string]any{"pack_id": invokedSkill.PackID, "pack_source": invokedSkill.PackSource,
			"command": invokedSkill.Command, "turn": turn.ID, "truncated": invokedSkill.Truncated}
		if invokedSkill.Truncated {
			payload["original_bytes"] = invokedSkill.OriginalBytes
		}
		if invokedSkill.Overrides != "" {
			// The command the operator typed ran this pack's text in place of
			// a lower-precedence pack's. The audit trail says so.
			payload["overrides"] = invokedSkill.Overrides
		}
		s.event("skill.pack_invoked", eventRefs{threadID: threadID, sessionID: created.ID}, payload)
	}
	s.event("turn.started", eventRefs{threadID: threadID, sessionID: created.ID},
		map[string]any{"turn": turn.ID, "model": model, "access_mode": mode, "harness": harnessID})
	return created, nil
}

// tryEnqueue parks a steer follow-up on the running turn via the durable
// queued_messages table (P19 / D49). False when nothing is running, the turn
// has already finished/stopped, or text is empty.
func (s *Server) tryEnqueue(threadID, text string) bool {
	_, ok := s.tryEnqueueWithMode(threadID, text, storepkg.QueueModeSteer, "")
	return ok
}

func (s *Server) tryEnqueueWithMode(threadID, text, mode, operatorID string) (storepkg.QueuedMessage, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return storepkg.QueuedMessage{}, false
	}
	host := s.liveHost(threadID)
	if host == nil || !host.isActive() {
		return storepkg.QueuedMessage{}, false
	}
	qm, err := s.enqueueQueuedMessage(threadID, text, mode, operatorID)
	if err != nil {
		return storepkg.QueuedMessage{}, false
	}
	// Lost-wakeup guard: if the running turn closed in the window between
	// host.isActive() and EnqueueMessage, try to reclaim our just-inserted row.
	// If CancelQueuedMessage succeeds (turn exit did not pop it), return false so
	// the caller starts a new turn immediately instead of stranding the row.
	if !host.isActive() {
		if _, cerr := s.cancelQueuedMessageWithOperator(threadID, qm.ID); cerr == nil {
			return storepkg.QueuedMessage{}, false
		}
	}
	s.emitQueueUpdated(threadID, "enqueued", &qm)
	if mode == storepkg.QueueModeSteer {
		host.notifySteer()
	}
	return qm, true
}

// markVoiceCallQueued flags the running turn so a voice_call steer's drain
// adds the brevity hint (Wave 2B). The flag is keyed by session id, matching
// what Steers() consumes.
func markVoiceCallQueued(s *Server, qm storepkg.QueuedMessage, voice bool, threadID string) {
	if !voice {
		return
	}
	host := s.liveHost(threadID)
	if host == nil || !host.isActive() {
		return
	}
	s.hostMu.Lock()
	sid := s.runningByThread[threadID]
	s.hostMu.Unlock()
	if sid != "" {
		s.voiceCalls.set(sid)
	}
	host.voiceNotify()
}

func (s *Server) notifyLiveSteer(threadID string) {
	if host := s.liveHost(threadID); host != nil {
		host.notifySteer()
	}
}

// liveHost is the thread's running session host, or nil.
func (s *Server) liveHost(threadID string) *sessionHost {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	id, ok := s.runningByThread[threadID]
	if !ok {
		return nil
	}
	return s.hosts[id]
}

// consumeSteers drains pending steer items (both durable queued_messages with
// mode='steer' and any legacy in-memory host steers) onto the running turn.
func (s *Server) consumeSteers(host *sessionHost, threadID, turnID, sessionID string) []string {
	lines := host.drainSteers()
	durable, err := s.store.DrainSteerQueuedMessages(threadID)
	if err == nil && len(durable) > 0 {
		for _, qm := range durable {
			s.takeQueueOperator(qm.ID)
			lines = append(lines, qm.Text)
		}
		s.emitQueueUpdated(threadID, "delivered", nil)
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		out = append(out, line)
		if turnID != "" {
			if err := s.recordTurnUserMessage(threadID, turnID, line, nil); err != nil {
				s.event("turn.steer_failed", eventRefs{threadID: threadID, sessionID: sessionID},
					map[string]any{"error": err.Error()})
			}
		}
		sid := sessionID
		s.emitThreadEvent(threadID, &sid, "turn.steered", map[string]any{"text": line})
		s.event("turn.steered", eventRefs{threadID: threadID, sessionID: sessionID},
			map[string]any{"text": line})
	}
	return out
}

// startQueuedFollowUp starts the next turn from lines that arrived after the
// model had already stopped. The operator-stop path does not call this.
// startTurn records the joined text once.
func (s *Server) startQueuedFollowUp(threadID string, lines []string) {
	s.startQueuedFollowUpFrom(threadID, lines, automationOrigin{}, "")
}

// startQueuedFollowUpWithOperator starts the next turn from leftover steers on
// a finishing session, preserving the session's authenticated operator identity.
func (s *Server) startQueuedFollowUpWithOperator(threadID string, lines []string, operatorID string) {
	s.startQueuedFollowUpFrom(threadID, lines, automationOrigin{}, operatorID)
}

// startQueuedFollowUpFrom is startQueuedFollowUp for lines that may descend
// from an automation or an authenticated operator: origin and operatorID ride
// the start context so the launched session is stamped before its goroutine runs.
func (s *Server) startQueuedFollowUpFrom(threadID string, lines []string, origin automationOrigin, operatorID string) {
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			kept = append(kept, line)
		}
	}
	if len(kept) == 0 {
		return
	}
	ctx := withAutomationOrigin(context.Background(), origin)
	if strings.TrimSpace(operatorID) != "" {
		ctx = withOperatorID(ctx, operatorID)
	}
	if _, err := s.startTurn(ctx, threadID, strings.Join(kept, "\n\n"), "", "", nil); err != nil {
		s.event("turn.followup_failed", eventRefs{threadID: threadID}, map[string]any{"error": err.Error()})
	}
}

// runningTurn reports the thread's running turn (via the running session's
// turn link) and the running session id. turnID "" means the running
// session is a legacy/child session with no turn.
func (s *Server) runningTurn(threadID string) (turnID, sessionID string, live bool) {
	sid, live := s.runningSession(threadID)
	if !live {
		return "", "", false
	}
	for _, t := range s.store.ListTurns(threadID) {
		if t.State == "running" && t.SessionID != nil && *t.SessionID == sid {
			return t.ID, sid, true
		}
	}
	return "", sid, true
}

// historyForThread is the thread's prior transcript as the loop's
// conversation history (Task 9.3): the user/assistant message pairs of the
// earlier turns, in order. Tool activity is not history — the model saw its
// own tool calls inside each turn's loop.
func (s *Server) historyForThread(threadID string) []agent.Message {
	msgs := s.store.ListMessages(threadID)
	out := make([]agent.Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, agent.Message{Role: m.Role, Content: m.Text})
	}
	return out
}

// rollbackTurn removes a turn and its messages (Task 9.3: a failed launch
// leaves no transcript residue). A fault removing is loud, never a silent
// drop.
func (s *Server) rollbackTurn(threadID, turnID string) {
	for _, m := range s.store.ListMessagesByTurn(turnID) {
		if err := s.store.DeleteMessage(m.ID); err != nil {
			s.event("turn.rollback_failed", eventRefs{threadID: threadID}, map[string]any{"error": err.Error()})
		}
	}
	if err := s.store.DeleteTurn(turnID); err != nil {
		s.event("turn.rollback_failed", eventRefs{threadID: threadID}, map[string]any{"error": err.Error()})
	}
}

// threadTitleMax bounds a thread title in runes — long enough for a
// sentence, short enough for a rail row.
const threadTitleMax = 120

// validThreadTitle trims a requested title and refuses an empty or
// oversized one (400, never truncated behind the operator's back).
func validThreadTitle(raw string) (string, error) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "", errInvalid("title must not be empty")
	}
	if strings.ContainsAny(t, "\r\n") {
		return "", errInvalid("title must be one line")
	}
	if utf8.RuneCountInString(t) > threadTitleMax {
		return "", errInvalid(fmt.Sprintf("title must be at most %d characters", threadTitleMax))
	}
	return t, nil
}

// autoTitleLen is where a derived title is cut (at a word boundary).
const autoTitleLen = 60

// titleFromPrompt derives a thread title from a prompt: the first
// non-empty line, whitespace collapsed, cut at a word boundary near
// autoTitleLen runes with an ellipsis. Deterministic — no model call.
func titleFromPrompt(text string) string {
	line := ""
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) != "" {
			line = l
			break
		}
	}
	line = strings.Join(strings.Fields(line), " ")
	r := []rune(line)
	if len(r) <= autoTitleLen {
		return line
	}
	cut := string(r[:autoTitleLen])
	if i := strings.LastIndex(cut, " "); i >= autoTitleLen/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,.;:-") + "…"
}

// autoTitleThread names a thread from its first prompt while it still
// carries the placeholder title ("thread <id>"). An operator-chosen title
// is never replaced. The rename is an event (thread.renamed, source
// first_prompt); a store failure is an event too and does not fail the
// turn — the thread keeps its placeholder, visibly.
func (s *Server) autoTitleThread(threadID, text string) {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return
	}
	// Placeholders: "thread <id>", and (four modes) "New chat" on a chat
	// thread. Any other title is operator-chosen and never replaced.
	if th.Title != "thread "+th.ID && !(th.Kind == storepkg.ThreadKindChat && th.Title == "New chat") {
		return
	}
	t := titleFromPrompt(text)
	if t == "" {
		return
	}
	th.Title = t
	if err := s.store.UpdateThread(th); err != nil {
		s.event("thread.rename_failed", eventRefs{threadID: threadID}, map[string]any{"error": err.Error(), "source": "first_prompt"})
		return
	}
	s.event("thread.renamed", eventRefs{threadID: threadID}, map[string]any{"title": t, "source": "first_prompt"})
}
