// P16 (D46) — Thread Interop & Pending User Questions.
//
// Part A: Cross-thread interop (list, read, send, wait, interrupt) with strict
// privilege ceiling (managed < standard < unmanaged), no self-send, durable
// provenance in thread_sends, and idempotent clientRequestId delivery.
//
// Part B: Durable pending user questions (ask_user, pending_question_list,
// pending_question_respond) with compare-and-set state machine in
// user_questions and hard separation from policy decisions (d_*) and P14
// secret requests (sr_*).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// Ratified D46 §5 / §7 defaults.
const (
	questionDefaultTimeout      = 10 * time.Minute
	questionMinTimeout          = 1 * time.Second
	questionMaxTimeout          = 60 * time.Minute
	questionMaxPendingPerThread = 3
	questionMaxItemsPerCall     = 4
	questionMaxOptionsPerItem   = 8

	threadWaitDefaultTimeout = 30 * time.Second
	threadWaitMinTimeout     = 100 * time.Millisecond
	threadWaitMaxTimeout     = 5 * time.Minute
	threadSendRestartWait    = 10 * time.Second
)

// QuestionOption is one selectable choice in a structured user question.
type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// QuestionItem is one structured question inside an ask_user call.
type QuestionItem struct {
	ID          string           `json:"id"`
	Header      string           `json:"header,omitempty"`
	Question    string           `json:"question"`
	Options     []QuestionOption `json:"options,omitempty"`
	MultiSelect bool             `json:"multiSelect,omitempty"`
	AllowCustom *bool            `json:"allowCustom,omitempty"`
}

// UserQuestionView is the wire representation returned over REST and WS.
type UserQuestionView struct {
	ID              string         `json:"id"`
	ThreadID        string         `json:"thread_id"`
	SessionID       string         `json:"session_id,omitempty"`
	ClientRequestID *string        `json:"client_request_id,omitempty"`
	Questions       []QuestionItem `json:"questions"`
	Answers         map[string]any `json:"answers,omitempty"`
	Status          string         `json:"status"`
	AnsweredBy      *string        `json:"answered_by,omitempty"`
	CancelReason    *string        `json:"cancel_reason,omitempty"`
	ExpiresAt       string         `json:"expires_at"`
	CreatedAt       string         `json:"created_at"`
	ResolvedAt      *string        `json:"resolved_at,omitempty"`
}

// ThreadSendView enriches ThreadSendRecord with the sender thread's title for
// immediate Web UI provenance rendering.
type ThreadSendView struct {
	storepkg.ThreadSendRecord
	SenderTitle string `json:"sender_title,omitempty"`
}

type questionResolution struct {
	Status     string
	QuestionID string
	Answers    map[string]any
	AnsweredBy string
	Reason     string
}

// questionStore owns process-scoped waiter channels and testable clocks/caps
// for P16 ask_user calls. Durable metadata lives in s.store (SQLite).
type questionStore struct {
	createMu sync.Mutex // serializes per-thread pending-cap check + create

	mu         sync.Mutex
	waiters    map[string][]chan questionResolution
	now        func() time.Time
	minTimeout time.Duration
	pendingCap int
}

func newQuestionStore() *questionStore {
	return &questionStore{
		waiters:    map[string][]chan questionResolution{},
		minTimeout: questionMinTimeout,
		pendingCap: questionMaxPendingPerThread,
	}
}

func (qs *questionStore) nowUTC() time.Time {
	qs.mu.Lock()
	fn := qs.now
	qs.mu.Unlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

func (qs *questionStore) nowRFC3339() string {
	return qs.nowUTC().Format(time.RFC3339)
}

func (qs *questionStore) getMinTimeout() time.Duration {
	qs.mu.Lock()
	d := qs.minTimeout
	qs.mu.Unlock()
	if d <= 0 {
		return questionMinTimeout
	}
	return d
}

func (qs *questionStore) getPendingCap() int {
	qs.mu.Lock()
	n := qs.pendingCap
	qs.mu.Unlock()
	if n <= 0 {
		return questionMaxPendingPerThread
	}
	return n
}

func (qs *questionStore) attach(qID string) chan questionResolution {
	ch := make(chan questionResolution, 1)
	qs.mu.Lock()
	qs.waiters[qID] = append(qs.waiters[qID], ch)
	qs.mu.Unlock()
	return ch
}

func (qs *questionStore) detach(qID string, target chan questionResolution) {
	qs.mu.Lock()
	defer qs.mu.Unlock()
	list := qs.waiters[qID]
	for i, ch := range list {
		if ch == target {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(qs.waiters, qID)
	} else {
		qs.waiters[qID] = list
	}
}

func (qs *questionStore) signal(qID string, res questionResolution) {
	qs.mu.Lock()
	list := qs.waiters[qID]
	delete(qs.waiters, qID)
	qs.mu.Unlock()
	for _, ch := range list {
		select {
		case ch <- res:
		default:
		}
	}
}

func userQuestionToView(rec storepkg.UserQuestion) UserQuestionView {
	var qs []QuestionItem
	if rec.QuestionsJSON != "" {
		_ = json.Unmarshal([]byte(rec.QuestionsJSON), &qs)
	}
	if qs == nil {
		qs = []QuestionItem{}
	}
	var ans map[string]any
	if rec.AnswersJSON != nil && *rec.AnswersJSON != "" {
		_ = json.Unmarshal([]byte(*rec.AnswersJSON), &ans)
	}
	return UserQuestionView{
		ID:              rec.ID,
		ThreadID:        rec.ThreadID,
		SessionID:       rec.SessionID,
		ClientRequestID: rec.ClientRequestID,
		Questions:       qs,
		Answers:         ans,
		Status:          rec.Status,
		AnsweredBy:      rec.AnsweredBy,
		CancelReason:    rec.CancelReason,
		ExpiresAt:       rec.ExpiresAt,
		CreatedAt:       rec.CreatedAt,
		ResolvedAt:      rec.ResolvedAt,
	}
}

func questionResolutionFromRecord(rec storepkg.UserQuestion) questionResolution {
	res := questionResolution{
		Status:     rec.Status,
		QuestionID: rec.ID,
	}
	if rec.AnswersJSON != nil && *rec.AnswersJSON != "" {
		var ans map[string]any
		if err := json.Unmarshal([]byte(*rec.AnswersJSON), &ans); err == nil {
			res.Answers = ans
		}
	}
	if rec.AnsweredBy != nil {
		res.AnsweredBy = *rec.AnsweredBy
	}
	if rec.CancelReason != nil {
		res.Reason = *rec.CancelReason
	}
	return res
}

// --- Privilege lattice (D46 §1.3 & §7.1) ------------------------------------

// accessModeRank defines the strict privilege lattice: managed < standard < unmanaged.
func accessModeRank(mode string) int {
	switch strings.TrimSpace(mode) {
	case modeManaged:
		return 1
	case modeStandard:
		return 2
	case modeUnmanaged:
		return 3
	default:
		return 0
	}
}

// checkInteropPrivilege refuses mutating cross-thread actions targeting a
// thread with a broader access_mode than the caller's thread (403).
func checkInteropPrivilege(caller, target Thread) error {
	if accessModeRank(target.AccessMode) > accessModeRank(caller.AccessMode) {
		return errForbidden(fmt.Sprintf(
			"cannot target thread %s (access_mode=%s) from thread %s (access_mode=%s): privilege escalation refused",
			target.ID, target.AccessMode, caller.ID, caller.AccessMode,
		))
	}
	return nil
}

// rejectForeignQueueID enforces D46 §1.3.4: pending user question operations
// strictly refuse policy decision IDs (d_*) and secret request IDs (sr_*).
func rejectForeignQueueID(id string) error {
	trimmed := strings.TrimSpace(id)
	if strings.HasPrefix(trimmed, "d_") {
		return errInvalid("requestId " + trimmed + " refers to a policy approval decision, not a pending user question")
	}
	if strings.HasPrefix(trimmed, "sr_") {
		return errInvalid("requestId " + trimmed + " refers to a secret request, not a pending user question")
	}
	return nil
}

// --- Part B: Pending User Questions -----------------------------------------

type askUserInput struct {
	Questions       []QuestionItem
	TimeoutMs       int64
	ClientRequestID string
}

func validateQuestions(items []QuestionItem) ([]QuestionItem, error) {
	if len(items) == 0 {
		return nil, errInvalid("questions must contain at least 1 item")
	}
	if len(items) > questionMaxItemsPerCall {
		return nil, errInvalid(fmt.Sprintf("questions must contain at most %d items", questionMaxItemsPerCall))
	}
	seen := make(map[string]bool, len(items))
	out := make([]QuestionItem, 0, len(items))
	for i, it := range items {
		it.ID = strings.TrimSpace(it.ID)
		it.Header = strings.TrimSpace(it.Header)
		it.Question = strings.TrimSpace(it.Question)
		if it.ID == "" {
			return nil, errInvalid(fmt.Sprintf("questions[%d].id is required", i))
		}
		if seen[it.ID] {
			return nil, errInvalid(fmt.Sprintf("duplicate question id %q", it.ID))
		}
		seen[it.ID] = true
		if it.Question == "" {
			return nil, errInvalid(fmt.Sprintf("questions[%d].question is required", i))
		}
		if len(it.Options) > questionMaxOptionsPerItem {
			return nil, errInvalid(fmt.Sprintf("questions[%d].options must contain at most %d options", i, questionMaxOptionsPerItem))
		}
		cleanOpts := make([]QuestionOption, 0, len(it.Options))
		for j, opt := range it.Options {
			opt.Label = strings.TrimSpace(opt.Label)
			opt.Description = strings.TrimSpace(opt.Description)
			if opt.Label == "" {
				return nil, errInvalid(fmt.Sprintf("questions[%d].options[%d].label is required", i, j))
			}
			cleanOpts = append(cleanOpts, opt)
		}
		it.Options = cleanOpts
		out = append(out, it)
	}
	return out, nil
}

func (s *Server) askUser(ctx context.Context, threadID, sessionID string, in askUserInput) (questionResolution, error) {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return questionResolution{}, errNotFound("thread " + threadID)
	}
	if th.ArchivedAt != nil {
		return questionResolution{}, errConflict("thread " + threadID + " is archived")
	}
	items, err := validateQuestions(in.Questions)
	if err != nil {
		return questionResolution{}, err
	}

	minT := s.questions.getMinTimeout()
	timeout := questionDefaultTimeout
	if in.TimeoutMs > 0 {
		timeout = time.Duration(in.TimeoutMs) * time.Millisecond
		if timeout < minT {
			return questionResolution{}, errInvalid(fmt.Sprintf("timeoutMs must be at least %d", minT.Milliseconds()))
		}
		if timeout > questionMaxTimeout {
			return questionResolution{}, errInvalid(fmt.Sprintf("timeoutMs must be at most %d", questionMaxTimeout.Milliseconds()))
		}
	} else if in.TimeoutMs < 0 {
		return questionResolution{}, errInvalid("timeoutMs must be positive")
	}

	qBytes, err := json.Marshal(items)
	if err != nil {
		return questionResolution{}, errInternal("marshal questions: " + err.Error())
	}

	cid := strings.TrimSpace(in.ClientRequestID)
	var rec storepkg.UserQuestion
	var createdNew bool
	var ch chan questionResolution

	s.questions.createMu.Lock()
	if cid != "" {
		if existing, found := s.store.GetUserQuestionByClientID(threadID, cid); found {
			rec = existing
			if rec.Status == storepkg.QuestionStatusPending {
				ch = s.questions.attach(rec.ID)
			}
		}
	}
	if rec.ID == "" {
		if s.store.CountPendingUserQuestions(threadID) >= s.questions.getPendingCap() {
			s.questions.createMu.Unlock()
			return questionResolution{}, errConflict(fmt.Sprintf("thread %s already has %d pending questions (limit reached)", threadID, s.questions.getPendingCap()))
		}
		nowT := s.questions.nowUTC()
		var cidPtr *string
		if cid != "" {
			c := cid
			cidPtr = &c
		}
		created, err := s.store.CreateUserQuestion(storepkg.UserQuestion{
			ThreadID:        threadID,
			SessionID:       sessionID,
			ClientRequestID: cidPtr,
			QuestionsJSON:   string(qBytes),
			Status:          storepkg.QuestionStatusPending,
			ExpiresAt:       nowT.Add(timeout).Format(time.RFC3339),
			CreatedAt:       nowT.Format(time.RFC3339),
		})
		if err != nil {
			s.questions.createMu.Unlock()
			return questionResolution{}, err
		}
		rec = created
		createdNew = true
		ch = s.questions.attach(rec.ID)
	}
	s.questions.createMu.Unlock()

	// Already terminal (idempotent retry on a previously resolved question).
	if rec.Status != storepkg.QuestionStatusPending {
		return questionResolutionFromRecord(rec), nil
	}

	if createdNew {
		view := userQuestionToView(rec)
		var sesPtr *string
		if sessionID != "" {
			sid := sessionID
			sesPtr = &sid
		}
		s.emitThreadEvent(threadID, sesPtr, "question.asked", view)
		s.event("question.asked", eventRefs{threadID: threadID, sessionID: sessionID}, map[string]any{
			"question_id":    rec.ID,
			"question_count": len(items),
			"expires_at":     rec.ExpiresAt,
		})
		// H1-B: a pending question raised by a child thread reactively wakes
		// its parent. maybeWakeParentThread runs in its own goroutine: it may
		// start a turn on the parent, which must never block the child's
		// ask_user wait. The goroutine is tracked on wakeWG so Close drains it
		// before the store closes (closed-DB wake panic fix).
		if th, ok := s.store.GetThread(threadID); ok && isSubagentThread(th) {
			s.spawnWakeEvaluation(th)
		}
	}

	// Recompute remaining wait window when attaching to an existing pending row.
	waitDur := timeout
	if !createdNew {
		if expT, err := time.Parse(time.RFC3339, rec.ExpiresAt); err == nil {
			rem := expT.Sub(s.questions.nowUTC())
			if rem < 0 {
				rem = 0
			}
			waitDur = rem
		}
	}
	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case res := <-ch:
		return res, nil
	case <-timer.C:
		s.questions.detach(rec.ID, ch)
		resolved, err := s.store.ResolveUserQuestionTerminal(rec.ID, storepkg.QuestionStatusTimedOut, "timed out waiting for answer", s.questions.nowRFC3339())
		if err != nil {
			if latest, ok := s.store.GetUserQuestion(rec.ID); ok {
				return questionResolutionFromRecord(latest), nil
			}
			return questionResolution{}, err
		}
		res := questionResolutionFromRecord(resolved)
		s.questions.signal(rec.ID, res)
		s.emitQuestionResolved(resolved)
		return res, nil
	case <-ctx.Done():
		s.questions.detach(rec.ID, ch)
		resolved, err := s.store.ResolveUserQuestionTerminal(rec.ID, storepkg.QuestionStatusCancelled, "session interrupted", s.questions.nowRFC3339())
		if err != nil {
			if latest, ok := s.store.GetUserQuestion(rec.ID); ok {
				return questionResolutionFromRecord(latest), nil
			}
			return questionResolution{}, ctx.Err()
		}
		res := questionResolutionFromRecord(resolved)
		s.questions.signal(rec.ID, res)
		s.emitQuestionResolved(resolved)
		return res, nil
	}
}

func (s *Server) emitQuestionResolved(rec storepkg.UserQuestion) {
	view := userQuestionToView(rec)
	var sesPtr *string
	if rec.SessionID != "" {
		sid := rec.SessionID
		sesPtr = &sid
	}
	s.emitThreadEvent(rec.ThreadID, sesPtr, "question.resolved", view)
	payload := map[string]any{
		"question_id": rec.ID,
		"status":      rec.Status,
	}
	if rec.AnsweredBy != nil {
		payload["answered_by"] = *rec.AnsweredBy
	}
	if rec.CancelReason != nil {
		payload["cancel_reason"] = *rec.CancelReason
	}
	s.event("question.resolved", eventRefs{threadID: rec.ThreadID, sessionID: rec.SessionID}, payload)
}

func (s *Server) respondUserQuestion(threadID, qID string, answers map[string]any, answeredBy string, callerThread *Thread) (UserQuestionView, error) {
	if err := rejectForeignQueueID(qID); err != nil {
		return UserQuestionView{}, err
	}
	targetTh, ok := s.store.GetThread(threadID)
	if !ok {
		return UserQuestionView{}, errNotFound("thread " + threadID)
	}
	if callerThread != nil {
		if err := checkInteropPrivilege(*callerThread, targetTh); err != nil {
			return UserQuestionView{}, err
		}
	}
	rec, ok := s.store.GetUserQuestion(qID)
	if !ok || rec.ThreadID != threadID {
		return UserQuestionView{}, errNotFound("user question " + qID)
	}
	if len(answers) == 0 {
		return UserQuestionView{}, errInvalid("answers must be a non-empty object")
	}
	ansBytes, err := json.Marshal(answers)
	if err != nil {
		return UserQuestionView{}, errInvalid("invalid answers payload: " + err.Error())
	}
	if strings.TrimSpace(answeredBy) == "" {
		answeredBy = "operator"
	}
	updated, err := s.store.AnswerUserQuestion(qID, string(ansBytes), answeredBy, s.questions.nowRFC3339())
	if err != nil {
		return UserQuestionView{}, err
	}
	s.questions.signal(qID, questionResolutionFromRecord(updated))
	s.emitQuestionResolved(updated)
	return userQuestionToView(updated), nil
}

func (s *Server) cancelUserQuestion(threadID, qID, reason string) (UserQuestionView, error) {
	if err := rejectForeignQueueID(qID); err != nil {
		return UserQuestionView{}, err
	}
	if _, ok := s.store.GetThread(threadID); !ok {
		return UserQuestionView{}, errNotFound("thread " + threadID)
	}
	rec, ok := s.store.GetUserQuestion(qID)
	if !ok || rec.ThreadID != threadID {
		return UserQuestionView{}, errNotFound("user question " + qID)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "cancelled by operator"
	}
	updated, err := s.store.ResolveUserQuestionTerminal(qID, storepkg.QuestionStatusCancelled, reason, s.questions.nowRFC3339())
	if err != nil {
		return UserQuestionView{}, err
	}
	s.questions.signal(qID, questionResolutionFromRecord(updated))
	s.emitQuestionResolved(updated)
	return userQuestionToView(updated), nil
}

// cancelThreadQuestions cancels all pending user questions on a thread (called
// on archive/delete per D46 §2 & §7.5) and unblocks waiting goroutines.
func (s *Server) cancelThreadQuestions(threadID, reason string) {
	if s.questions == nil {
		return
	}
	ts := s.questions.nowRFC3339()
	for _, q := range s.store.ListPendingUserQuestions(threadID) {
		updated, err := s.store.ResolveUserQuestionTerminal(q.ID, storepkg.QuestionStatusCancelled, reason, ts)
		if err != nil {
			continue
		}
		s.questions.signal(q.ID, questionResolutionFromRecord(updated))
		s.emitQuestionResolved(updated)
	}
}

// settleUserQuestionsOnRecovery marks any orphaned pending user_questions rows
// as expired on server startup (D46 §2 & §7.5).
func (s *Server) settleUserQuestionsOnRecovery() {
	if s.questions == nil {
		return
	}
	ts := s.questions.nowRFC3339()
	for _, q := range s.store.ListPendingUserQuestions("") {
		updated, err := s.store.ResolveUserQuestionTerminal(q.ID, storepkg.QuestionStatusExpired, "server restarted", ts)
		if err != nil {
			continue
		}
		s.event("question.resolved", eventRefs{threadID: updated.ThreadID, sessionID: updated.SessionID}, map[string]any{
			"question_id":   updated.ID,
			"status":        updated.Status,
			"cancel_reason": "server restarted",
		})
	}
}

// --- Part A: Cross-Thread Interop -------------------------------------------

type threadSendResult struct {
	Record     storepkg.ThreadSendRecord `json:"send"`
	Idempotent bool                      `json:"idempotent,omitempty"`
}

func truncateExcerpt(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…"
}

// resolveThreadSendTarget accepts a thread ID or a standing Tomte's ID
// (tomte_*) for thread_send's target: callers reach for the Tomte they mean
// (e.g. "message Oracle") and pass its Tomte ID instead of the backing
// thread's. When the ID names a Tomte with a started backing thread, the
// resolved thread ID is returned so every existing check (privilege,
// archive, worktree, idempotency, policy) runs against the real thread.
// The ID is returned unchanged when it is already a thread, names no Tomte,
// or the Tomte has not started yet.
func (s *Server) resolveThreadSendTarget(targetThreadID string) string {
	if strings.HasPrefix(targetThreadID, "tomte_") {
		if tm, ok := s.store.GetTomte(targetThreadID); ok && tm.ThreadID != "" {
			if _, exists := s.store.GetThread(tm.ThreadID); exists {
				return tm.ThreadID
			}
		}
	}
	return targetThreadID
}

func (s *Server) sendToThread(ctx context.Context, senderThreadID, targetThreadID, message, mode, clientRequestID string) (threadSendResult, error) {
	senderThreadID = strings.TrimSpace(senderThreadID)
	targetThreadID = strings.TrimSpace(targetThreadID)
	message = strings.TrimSpace(message)
	mode = strings.TrimSpace(mode)
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "queue", "steer", "restart":
	default:
		return threadSendResult{}, errInvalid("mode must be one of auto, queue, steer, restart")
	}
	if targetThreadID == "" {
		return threadSendResult{}, errInvalid("threadId is required")
	}
	if message == "" {
		return threadSendResult{}, errInvalid("message is required")
	}

	// Accept a standing Tomte's ID for its backing thread (real incident:
	// thread_send was called with a tomte_* ID instead of the thread ID).
	targetThreadID = s.resolveThreadSendTarget(targetThreadID)

	targetTh, ok := s.store.GetThread(targetThreadID)
	if !ok {
		return threadSendResult{}, errNotFound("thread not found: " + targetThreadID)
	}

	var senderTitle string
	if senderThreadID != "" {
		if senderThreadID == targetThreadID {
			return threadSendResult{}, errInvalid("thread_send cannot target the calling thread itself")
		}
		callerTh, ok := s.store.GetThread(senderThreadID)
		if !ok {
			return threadSendResult{}, errNotFound("sender thread not found: " + senderThreadID)
		}
		if err := checkInteropPrivilege(callerTh, targetTh); err != nil {
			return threadSendResult{}, err
		}
		senderTitle = callerTh.Title
	} else {
		senderTitle = "operator"
	}

	if targetTh.ArchivedAt != nil {
		return threadSendResult{}, errConflict("thread " + targetThreadID + " is archived")
	}
	if targetTh.WorktreePath == "" {
		return threadSendResult{}, errConflict("thread " + targetThreadID + " has no worktree (read-only project)")
	}

	cid := strings.TrimSpace(clientRequestID)
	senderKey := senderThreadID
	if senderKey == "" {
		senderKey = "operator"
	}
	if cid != "" {
		if existing, found := s.store.GetThreadSendByClientID(senderKey, targetThreadID, cid); found {
			return threadSendResult{Record: existing, Idempotent: true}, nil
		}
	}

	var delivery string
	switch mode {
	case "steer":
		if !s.tryEnqueue(targetThreadID, message) {
			return threadSendResult{}, errConflict("thread " + targetThreadID + " has no running session to steer")
		}
		delivery = "queued"
	case "auto", "queue":
		qMode := storepkg.QueueModeSteer
		if mode == "queue" {
			qMode = storepkg.QueueModeQueue
		}
		enqueueOp := systemInternalOpID
		if opID, ok := operatorIDFromCtx(ctx); ok {
			enqueueOp = opID
		}
		if _, ok := s.tryEnqueueWithMode(targetThreadID, message, qMode, enqueueOp); ok {
			delivery = "queued"
		} else {
			if _, err := s.startTurn(ctx, targetThreadID, message, "", "", nil); err != nil {
				var c errConflict
				if errors.As(err, &c) {
					if _, ok := s.tryEnqueueWithMode(targetThreadID, message, qMode, enqueueOp); ok {
						delivery = "queued"
					} else {
						return threadSendResult{}, err
					}
				} else {
					return threadSendResult{}, err
				}
			} else {
				delivery = "started"
			}
		}
	case "restart":
		restarted := false
		if sid, live := s.runningSession(targetThreadID); live {
			host := s.liveHost(targetThreadID)
			if _, err := s.stopSession(ctx, sid); err != nil {
				// If it already settled concurrently, fall through to startTurn.
				var c errConflict
				if !errors.As(err, &c) {
					return threadSendResult{}, err
				}
			}
			if host != nil && host.settled != nil {
				timer := time.NewTimer(threadSendRestartWait)
				select {
				case <-host.settled:
					timer.Stop()
				case <-timer.C:
					return threadSendResult{}, errConflict("timed out waiting for target thread session to stop before restart")
				case <-ctx.Done():
					timer.Stop()
					return threadSendResult{}, ctx.Err()
				}
			}
			restarted = true
		}
		if _, err := s.startTurn(ctx, targetThreadID, message, "", "", nil); err != nil {
			return threadSendResult{}, err
		}
		if restarted {
			delivery = "restarted"
		} else {
			delivery = "started"
		}
	}

	var turnIDPtr *string
	if turns := s.store.ListTurns(targetThreadID); len(turns) > 0 {
		tid := turns[len(turns)-1].ID
		turnIDPtr = &tid
	}
	var cidPtr *string
	if cid != "" {
		c := cid
		cidPtr = &c
	}
	rec, err := s.store.CreateThreadSend(storepkg.ThreadSendRecord{
		SenderThreadID:  senderKey,
		TargetThreadID:  targetThreadID,
		ClientRequestID: cidPtr,
		Mode:            mode,
		Delivery:        delivery,
		TurnID:          turnIDPtr,
		MessageExcerpt:  truncateExcerpt(message, 200),
		CreatedAt:       nowRFC3339(),
	})
	if err != nil {
		// In case of a concurrent race on the same clientRequestId, return the winner.
		var sc storepkg.Conflict
		if cid != "" && errors.As(err, &sc) {
			if existing, found := s.store.GetThreadSendByClientID(senderKey, targetThreadID, cid); found {
				return threadSendResult{Record: existing, Idempotent: true}, nil
			}
		}
		return threadSendResult{}, err
	}

	evtPayload := map[string]any{
		"send_id":          rec.ID,
		"sender_thread_id": rec.SenderThreadID,
		"sender_title":     senderTitle,
		"target_thread_id": rec.TargetThreadID,
		"target_title":     targetTh.Title,
		"mode":             rec.Mode,
		"delivery":         rec.Delivery,
		"message_excerpt":  rec.MessageExcerpt,
		"created_at":       rec.CreatedAt,
	}
	if rec.TurnID != nil {
		evtPayload["turn_id"] = *rec.TurnID
	}
	s.emitThreadEvent(targetThreadID, nil, "thread.inter_message", evtPayload)
	if senderThreadID != "" {
		s.emitThreadEvent(senderThreadID, nil, "thread.inter_message", evtPayload)
	}
	s.event("thread.inter_message", eventRefs{threadID: targetThreadID}, evtPayload)

	return threadSendResult{Record: rec}, nil
}

type threadWaitResult struct {
	ThreadID      string  `json:"threadId"`
	Settled       bool    `json:"settled"`
	TimedOut      bool    `json:"timedOut"`
	Status        string  `json:"status"`
	SessionID     string  `json:"sessionId,omitempty"`
	LatestTurnID  string  `json:"latestTurnId,omitempty"`
	LatestSummary string  `json:"latestSummary,omitempty"`
	Error         *string `json:"error,omitempty"`
}

func (s *Server) threadWaitSnapshot(targetThreadID string, settled, timedOut bool) threadWaitResult {
	res := threadWaitResult{
		ThreadID: targetThreadID,
		Settled:  settled,
		TimedOut: timedOut,
		Status:   "idle",
	}
	if sid, live := s.runningSession(targetThreadID); live {
		res.Status = "running"
		res.SessionID = sid
	} else if sessions := s.store.ListSessions(targetThreadID); len(sessions) > 0 {
		latest := sessions[len(sessions)-1]
		res.SessionID = latest.ID
		res.Status = latest.Status
		res.Error = latest.Error
		if latest.FinalContent != nil {
			res.LatestSummary = truncateExcerpt(*latest.FinalContent, 400)
		}
	}
	if turns := s.store.ListTurns(targetThreadID); len(turns) > 0 {
		res.LatestTurnID = turns[len(turns)-1].ID
	}
	return res
}

func (s *Server) waitForThread(ctx context.Context, targetThreadID string, timeoutMs int64) (threadWaitResult, error) {
	targetThreadID = strings.TrimSpace(targetThreadID)
	if targetThreadID == "" {
		return threadWaitResult{}, errInvalid("threadId is required")
	}
	if _, ok := s.store.GetThread(targetThreadID); !ok {
		return threadWaitResult{}, errNotFound("thread " + targetThreadID)
	}

	timeout := threadWaitDefaultTimeout
	if timeoutMs > 0 {
		timeout = time.Duration(timeoutMs) * time.Millisecond
		if timeout < threadWaitMinTimeout {
			timeout = threadWaitMinTimeout
		}
		if timeout > threadWaitMaxTimeout {
			timeout = threadWaitMaxTimeout
		}
	} else if timeoutMs < 0 {
		return threadWaitResult{}, errInvalid("timeoutMs must be positive")
	}

	host := s.liveHost(targetThreadID)
	if host == nil || host.settled == nil {
		return s.threadWaitSnapshot(targetThreadID, true, false), nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-host.settled:
		return s.threadWaitSnapshot(targetThreadID, true, false), nil
	case <-timer.C:
		// D46 §6.4: timeout returns {timedOut: true} without interrupting target.
		return s.threadWaitSnapshot(targetThreadID, false, true), nil
	case <-ctx.Done():
		return threadWaitResult{}, ctx.Err()
	}
}

type threadInterruptResult struct {
	ThreadID    string `json:"threadId"`
	Interrupted bool   `json:"interrupted"`
	SessionID   string `json:"sessionId,omitempty"`
	Status      string `json:"status"`
}

func (s *Server) interruptThread(ctx context.Context, callerThreadID, targetThreadID string) (threadInterruptResult, error) {
	callerThreadID = strings.TrimSpace(callerThreadID)
	targetThreadID = strings.TrimSpace(targetThreadID)
	if targetThreadID == "" {
		return threadInterruptResult{}, errInvalid("threadId is required")
	}
	targetTh, ok := s.store.GetThread(targetThreadID)
	if !ok {
		return threadInterruptResult{}, errNotFound("thread " + targetThreadID)
	}
	if callerThreadID != "" {
		callerTh, ok := s.store.GetThread(callerThreadID)
		if !ok {
			return threadInterruptResult{}, errNotFound("caller thread " + callerThreadID)
		}
		if err := checkInteropPrivilege(callerTh, targetTh); err != nil {
			return threadInterruptResult{}, err
		}
	}
	sid, live := s.runningSession(targetThreadID)
	if !live {
		return threadInterruptResult{
			ThreadID:    targetThreadID,
			Interrupted: false,
			Status:      "idle",
		}, nil
	}
	ses, err := s.stopSession(ctx, sid)
	if err != nil {
		var c errConflict
		if errors.As(err, &c) {
			return threadInterruptResult{
				ThreadID:    targetThreadID,
				Interrupted: false,
				SessionID:   sid,
				Status:      "idle",
			}, nil
		}
		return threadInterruptResult{}, err
	}
	return threadInterruptResult{
		ThreadID:    targetThreadID,
		Interrupted: true,
		SessionID:   ses.ID,
		Status:      ses.Status,
	}, nil
}

// --- Operator REST handlers (D46 §1.4) --------------------------------------

func (s *Server) handleListQuestions(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	if _, ok := s.store.GetThread(threadID); !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	rows := s.store.ListUserQuestions(threadID, 50)
	out := make([]UserQuestionView, 0, len(rows))
	for _, row := range rows {
		out = append(out, userQuestionToView(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"questions": out})
}

func (s *Server) handleRespondQuestion(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	qID := r.PathValue("qId")
	var req struct {
		Answers map[string]any `json:"answers"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	view, err := s.respondUserQuestion(threadID, qID, req.Answers, "operator", nil)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"question": view})
}

func (s *Server) handleCancelQuestion(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	qID := r.PathValue("qId")
	var req struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req)
	}
	view, err := s.cancelUserQuestion(threadID, qID, req.Reason)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"question": view})
}

func (s *Server) handleSendThreadMessage(w http.ResponseWriter, r *http.Request) {
	targetID := r.PathValue("id")
	var req struct {
		Message         string `json:"message"`
		Mode            string `json:"mode"`
		ClientRequestID string `json:"client_request_id"`
		SenderThreadID  string `json:"sender_thread_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	res, err := s.sendToThread(r.Context(), req.SenderThreadID, targetID, req.Message, req.Mode, req.ClientRequestID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	status := http.StatusAccepted
	if res.Idempotent {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (s *Server) handleListThreadSends(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	if _, ok := s.store.GetThread(threadID); !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	rows := s.store.ListThreadSends(threadID, 50)
	titleCache := map[string]string{}
	out := make([]ThreadSendView, 0, len(rows))
	for _, row := range rows {
		title, cached := titleCache[row.SenderThreadID]
		if !cached {
			if row.SenderThreadID == "operator" || row.SenderThreadID == "" {
				title = "operator"
			} else if st, ok := s.store.GetThread(row.SenderThreadID); ok {
				title = st.Title
			} else {
				title = row.SenderThreadID
			}
			titleCache[row.SenderThreadID] = title
		}
		out = append(out, ThreadSendView{
			ThreadSendRecord: row,
			SenderTitle:      title,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sends": out})
}
