package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	agentpolicy "github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

func writeTestChatCompletion(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "chatcmpl-test",
		"object":  "chat.completion",
		"created": 1700000000,
		"model":   "qwen",
		"choices": []map[string]any{{
			"index":         0,
			"finish_reason": "stop",
			"message":       map[string]any{"role": "assistant", "content": content},
		}},
	})
}

func newInteropTestServer(t *testing.T, llmHandler http.Handler) *testServer {
	t.Helper()
	var llmURL string
	if llmHandler != nil {
		srv := httptest.NewServer(llmHandler)
		t.Cleanup(srv.Close)
		llmURL = srv.URL + "/v1"
	}
	return newTestServerWith(t, func(c *Config) {
		if llmURL != "" {
			c.InferenceURL = llmURL
			c.InferenceAPIKey = "test-key"
		}
	})
}

func waitPendingQuestions(t *testing.T, srv *Server, threadID string, wantCount int) []storepkg.UserQuestion {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		qs := srv.store.ListPendingUserQuestions(threadID)
		if len(qs) >= wantCount {
			return qs
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("thread %s never reached %d pending user questions", threadID, wantCount)
	return nil
}

func waitThreadSettled(t *testing.T, srv *Server, threadID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, live := srv.runningSession(threadID); !live {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("thread %s session did not settle in time", threadID)
}

// TestInteropListReadSendAndIdempotency verifies P16 §6 AC #1 and #2:
// thread_list, thread_read (paginated), thread_send (auto + idempotent
// clientRequestId + self-send refusal + provenance in thread_sends + REST).
func TestInteropListReadSendAndIdempotency(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "ack from target"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")

	tA := h.createThread(pid, map[string]any{"title": "Orchestrator Alpha"})
	tB := h.createThread(pid, map[string]any{"title": "Worker Beta"})
	idA, idB := str(tA, "id"), str(tB, "id")

	// 1. thread_list from A sees both threads.
	listTool := &threadListTool{server: h.srv, threadID: idA}
	res := listTool.Execute(map[string]any{"titleContains": "Beta"})
	if res.Error != "" {
		t.Fatalf("thread_list error: %s", res.Error)
	}
	var listOut struct {
		Threads []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Status string `json:"status"`
		} `json:"threads"`
	}
	if err := json.Unmarshal([]byte(res.Output), &listOut); err != nil {
		t.Fatalf("unmarshal thread_list: %v", err)
	}
	if len(listOut.Threads) != 1 || listOut.Threads[0].ID != idB || listOut.Threads[0].Status != "idle" {
		t.Fatalf("unexpected thread_list result: %+v", listOut.Threads)
	}

	// 2. Self-send is refused loudly (D46 §1.3.2 / §7.2).
	sendTool := &threadSendTool{server: h.srv, threadID: idA, ctx: context.Background()}
	selfRes := sendTool.Execute(map[string]any{"threadId": idA, "message": "talk to myself"})
	if selfRes.Error == "" || !strings.Contains(selfRes.Error, "cannot target the calling thread") {
		t.Fatalf("expected self-send refusal, got: %+v", selfRes)
	}

	// Also verify HTTP REST self-send returns 400.
	recSelf := reqRaw(t, h, http.MethodPost, "/api/v1/threads/"+idA+"/send", map[string]any{
		"message":          "self via REST",
		"sender_thread_id": idA,
	})
	if recSelf.Code != http.StatusBadRequest {
		t.Fatalf("REST self-send status = %d, want 400 (%s)", recSelf.Code, recSelf.Body.String())
	}

	// 3. Steer while idle is refused loudly (409).
	steerIdle := sendTool.Execute(map[string]any{"threadId": idB, "message": "steer idle", "mode": "steer"})
	if steerIdle.Error == "" || !strings.Contains(steerIdle.Error, "no running session") {
		t.Fatalf("expected steer-while-idle error, got: %+v", steerIdle)
	}

	// 4. thread_send auto starts a turn on B and records durable provenance.
	sendRes := sendTool.Execute(map[string]any{
		"threadId":        idB,
		"message":         "please run checks",
		"mode":            "auto",
		"clientRequestId": "send-alpha-1",
	})
	if sendRes.Error != "" {
		t.Fatalf("thread_send error: %s", sendRes.Error)
	}
	var sendOut map[string]any
	if err := json.Unmarshal([]byte(sendRes.Output), &sendOut); err != nil {
		t.Fatalf("unmarshal sendOut: %v", err)
	}
	if sendOut["delivery"] != "started" || sendOut["idempotent"] != false {
		t.Fatalf("unexpected first sendOut: %+v", sendOut)
	}
	waitThreadSettled(t, h.srv, idB)

	// 5. Duplicate clientRequestId is idempotent and does NOT start a second turn.
	dupRes := sendTool.Execute(map[string]any{
		"threadId":        idB,
		"message":         "please run checks",
		"mode":            "auto",
		"clientRequestId": "send-alpha-1",
	})
	if dupRes.Error != "" {
		t.Fatalf("duplicate thread_send error: %s", dupRes.Error)
	}
	var dupOut map[string]any
	_ = json.Unmarshal([]byte(dupRes.Output), &dupOut)
	if dupOut["idempotent"] != true || dupOut["sendId"] != sendOut["sendId"] {
		t.Fatalf("expected idempotent hit with same sendId, got %+v vs %+v", dupOut, sendOut)
	}
	if turns := h.srv.store.ListTurns(idB); len(turns) != 1 {
		t.Fatalf("expected 1 turn on B after idempotent retry, got %d", len(turns))
	}

	// 6. GET /api/v1/threads/{idB}/sends carries sender_title provenance.
	recSends := reqRaw(t, h, http.MethodGet, "/api/v1/threads/"+idB+"/sends", nil)
	if recSends.Code != http.StatusOK {
		t.Fatalf("GET sends status = %d: %s", recSends.Code, recSends.Body.String())
	}
	var sendsResp struct {
		Sends []ThreadSendView `json:"sends"`
	}
	if err := json.Unmarshal(recSends.Body.Bytes(), &sendsResp); err != nil {
		t.Fatalf("unmarshal sendsResp: %v", err)
	}
	if len(sendsResp.Sends) != 1 || sendsResp.Sends[0].SenderTitle != "Orchestrator Alpha" {
		t.Fatalf("unexpected sends provenance: %+v", sendsResp.Sends)
	}

	// 7. thread_read returns paginated turns & messages for B.
	readTool := &threadReadTool{server: h.srv}
	readRes := readTool.Execute(map[string]any{"threadId": idB, "view": "messages", "limit": 10})
	if readRes.Error != "" {
		t.Fatalf("thread_read error: %s", readRes.Error)
	}
	var readOut struct {
		TotalTurns int `json:"totalTurns"`
		Turns      []struct {
			Messages []struct {
				Role string `json:"role"`
				Text string `json:"text"`
			} `json:"messages"`
		} `json:"turns"`
	}
	if err := json.Unmarshal([]byte(readRes.Output), &readOut); err != nil {
		t.Fatalf("unmarshal readOut: %v", err)
	}
	if readOut.TotalTurns != 1 || len(readOut.Turns) != 1 || len(readOut.Turns[0].Messages) < 2 {
		t.Fatalf("unexpected thread_read output: %+v", readOut)
	}
}

// TestInteropNoPrivilegeEscalationAndPolicyTiers verifies P16 §6 AC #3 and §5:
// managed < standard < unmanaged ceiling (403) + same-project free vs cross-project held.
func TestInteropNoPrivilegeEscalationAndPolicyTiers(t *testing.T) {
	h := newInteropTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestChatCompletion(w, "ok")
	}))
	repo1 := newCommittedRepo(t)
	repo2 := newCommittedRepo(t)
	p1 := h.openProject(repo1, nil)
	p2 := h.openProject(repo2, nil)

	tStd := h.createThread(str(p1, "id"), map[string]any{"title": "Standard Caller"})
	tUnm := h.createThread(str(p1, "id"), map[string]any{"title": "Unmanaged Target"})
	tOtherProj := h.createThread(str(p2, "id"), map[string]any{"title": "Other Project"})
	idStd, idUnm, idOther := str(tStd, "id"), str(tUnm, "id"), str(tOtherProj, "id")
	if recPatch := reqRaw(t, h, http.MethodPatch, "/api/v1/threads/"+idUnm, map[string]any{"access_mode": "unmanaged"}); recPatch.Code != http.StatusOK {
		t.Fatalf("PATCH access_mode unmanaged: status=%d body=%s", recPatch.Code, recPatch.Body.String())
	}

	// REST send from standard -> unmanaged must return 403 Forbidden.
	rec := reqRaw(t, h, http.MethodPost, "/api/v1/threads/"+idUnm+"/send", map[string]any{
		"message":          "try escalate",
		"sender_thread_id": idStd,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("standard -> unmanaged send status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}

	// Agent tools: thread_send, thread_interrupt, pending_question_respond all refuse escalation.
	sendRes := (&threadSendTool{server: h.srv, threadID: idStd}).Execute(map[string]any{
		"threadId": idUnm, "message": "escalate",
	})
	if sendRes.Error == "" || !strings.Contains(sendRes.Error, "privilege escalation refused") {
		t.Fatalf("expected thread_send escalation error, got: %+v", sendRes)
	}

	intRes := (&threadInterruptTool{server: h.srv, threadID: idStd}).Execute(map[string]any{
		"threadId": idUnm,
	})
	if intRes.Error == "" || !strings.Contains(intRes.Error, "privilege escalation refused") {
		t.Fatalf("expected thread_interrupt escalation error, got: %+v", intRes)
	}

	// Seed a pending question on unmanaged thread and try answering from standard thread.
	q, err := h.srv.store.CreateUserQuestion(storepkg.UserQuestion{
		ThreadID:      idUnm,
		QuestionsJSON: `[{"id":"q1","question":"allow?"}]`,
		ExpiresAt:     time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateUserQuestion: %v", err)
	}
	respRes := (&pendingQuestionRespondTool{server: h.srv, threadID: idStd}).Execute(map[string]any{
		"threadId":  idUnm,
		"requestId": q.ID,
		"answers":   map[string]any{"q1": "yes"},
	})
	if respRes.Error == "" || !strings.Contains(respRes.Error, "privilege escalation refused") {
		t.Fatalf("expected pending_question_respond escalation error, got: %+v", respRes)
	}

	// Policy tiering: same-project free, cross-project held in standard/managed, free in unmanaged.
	sameProjCheck := func(targetID string) bool {
		if targetID == "" || targetID == idStd {
			return true
		}
		th, ok := h.srv.store.GetThread(targetID)
		return ok && th.ProjectID == str(p1, "id")
	}

	stdPol := newTieredPolicy(h.srv.decisions, idStd, "s_1", modeStandard, repo1, nil, nil, nil)
	stdPol.setSameProjectCheck(sameProjCheck)

	for _, readTool := range []string{threadListToolName, threadReadToolName, threadWaitToolName, askUserToolName, pendingQuestionListToolName} {
		tier, _, _ := stdPol.classifyEffect(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: readTool, Args: map[string]any{"threadId": idOther}})
		if tier != tierFree {
			t.Fatalf("standard mode %s tier = %q, want free", readTool, tier)
		}
	}
	for _, mutTool := range []string{threadSendToolName, threadInterruptToolName, pendingQuestionRespondToolName} {
		tierSame, _, _ := stdPol.classifyEffect(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: mutTool, Args: map[string]any{"threadId": idUnm}})
		if tierSame != tierFree {
			t.Fatalf("standard mode same-project %s tier = %q, want free", mutTool, tierSame)
		}
		tierCross, _, _ := stdPol.classifyEffect(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: mutTool, Args: map[string]any{"threadId": idOther}})
		if tierCross != tierHeld {
			t.Fatalf("standard mode cross-project %s tier = %q, want held", mutTool, tierCross)
		}
	}

	unmPol := newTieredPolicy(h.srv.decisions, idUnm, "s_2", modeUnmanaged, repo1, nil, nil, nil)
	unmPol.setSameProjectCheck(sameProjCheck)
	tierUnmCross, _, _ := unmPol.classifyEffect(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: threadSendToolName, Args: map[string]any{"threadId": idOther}})
	if tierUnmCross != tierFree {
		t.Fatalf("unmanaged mode cross-project thread_send tier = %q, want free", tierUnmCross)
	}
}

// TestInteropWaitAndInterrupt verifies P16 §6 AC #4:
// thread_wait returns {timedOut: true} without interrupting target; thread_interrupt
// stops target cleanly; thread_wait then settles.
func TestInteropWaitAndInterrupt(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	h := newInteropTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			writeTestChatCompletion(w, "finished slow work")
		case <-r.Context().Done():
		}
	}))
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	tA := h.createThread(pid, map[string]any{"title": "Waiter"})
	tB := h.createThread(pid, map[string]any{"title": "Slow Target"})
	idA, idB := str(tA, "id"), str(tB, "id")

	// Start a slow turn on B via thread_send.
	sendRes := (&threadSendTool{server: h.srv, threadID: idA}).Execute(map[string]any{
		"threadId": idB, "message": "do slow work",
	})
	if sendRes.Error != "" {
		t.Fatalf("thread_send: %s", sendRes.Error)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("target turn did not reach LLM")
	}

	// Wait with short timeout: must return timedOut=true and leave B running.
	waitTool := &threadWaitTool{server: h.srv, ctx: context.Background()}
	wRes := waitTool.Execute(map[string]any{"threadId": idB, "timeoutMs": 150})
	if wRes.Error != "" {
		t.Fatalf("thread_wait error: %s", wRes.Error)
	}
	var wOut threadWaitResult
	_ = json.Unmarshal([]byte(wRes.Output), &wOut)
	if !wOut.TimedOut || wOut.Settled || wOut.Status != "running" {
		t.Fatalf("expected timedOut=true running, got %+v", wOut)
	}
	if _, live := h.srv.runningSession(idB); !live {
		t.Fatal("thread_wait timeout interrupted target session (forbidden)")
	}

	// Now interrupt B via thread_interrupt and wait for settlement.
	intRes := (&threadInterruptTool{server: h.srv, threadID: idA}).Execute(map[string]any{"threadId": idB})
	if intRes.Error != "" {
		t.Fatalf("thread_interrupt error: %s", intRes.Error)
	}
	var intOut threadInterruptResult
	_ = json.Unmarshal([]byte(intRes.Output), &intOut)
	if !intOut.Interrupted {
		t.Fatalf("expected interrupted=true, got %+v", intOut)
	}

	wRes2 := waitTool.Execute(map[string]any{"threadId": idB, "timeoutMs": 5000})
	if wRes2.Error != "" {
		t.Fatalf("thread_wait after interrupt error: %s", wRes2.Error)
	}
	var wOut2 threadWaitResult
	_ = json.Unmarshal([]byte(wRes2.Output), &wOut2)
	if !wOut2.Settled || wOut2.TimedOut {
		t.Fatalf("expected settled=true after interrupt, got %+v", wOut2)
	}
}

// TestAskUserRoundTripCancelTimeoutAndForeignQueueRefusal verifies P16 §6 AC #5, #6, #7:
// ask_user blocks -> REST respond unblocks -> CAS race -> refuse d_*/sr_* ->
// cancel, timeout, archive-cancel, and restart recovery.
func TestAskUserRoundTripCancelTimeoutAndForeignQueueRefusal(t *testing.T) {
	h := newTestServerWith(t, nil)
	h.srv.questions.minTimeout = 50 * time.Millisecond

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "Ask User Thread"})
	tid := str(th, "id")

	// 1. Blocking ask_user -> operator REST respond -> unblocks with exact answers.
	askTool := &askUserTool{server: h.srv, threadID: tid, sessionID: "s_1_test", ctx: context.Background()}
	doneCh := make(chan string, 1)
	go func() {
		r := askTool.Execute(map[string]any{
			"questions": []map[string]any{
				{
					"id":       "deploy_env",
					"header":   "Environment",
					"question": "Which environment should I deploy to?",
					"options": []map[string]any{
						{"label": "staging", "description": "Safe pre-prod"},
						{"label": "production", "description": "Live traffic"},
					},
				},
			},
			"clientRequestId": "ask-1",
		})
		if r.Error != "" {
			doneCh <- "ERR:" + r.Error
			return
		}
		doneCh <- r.Output
	}()

	pending := waitPendingQuestions(t, h.srv, tid, 1)
	qID := pending[0].ID

	// Thread annotation exposes pending_question_count == 1.
	recTh := reqRaw(t, h, http.MethodGet, "/api/v1/threads/"+tid, nil)
	var thView Thread
	_ = json.Unmarshal(recTh.Body.Bytes(), &thView)
	if thView.PendingQuestionCount != 1 {
		t.Fatalf("pending_question_count = %d, want 1", thView.PendingQuestionCount)
	}

	// GET /api/v1/threads/{tid}/questions returns the pending question.
	recList := reqRaw(t, h, http.MethodGet, "/api/v1/threads/"+tid+"/questions", nil)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET questions status = %d", recList.Code)
	}

	// Operator responds via REST.
	recAns := reqRaw(t, h, http.MethodPost, "/api/v1/threads/"+tid+"/questions/"+qID+"/respond", map[string]any{
		"answers": map[string]any{"deploy_env": "staging"},
	})
	if recAns.Code != http.StatusOK {
		t.Fatalf("POST respond status = %d: %s", recAns.Code, recAns.Body.String())
	}

	// Second respond races cleanly with 409 Conflict.
	recAns2 := reqRaw(t, h, http.MethodPost, "/api/v1/threads/"+tid+"/questions/"+qID+"/respond", map[string]any{
		"answers": map[string]any{"deploy_env": "production"},
	})
	if recAns2.Code != http.StatusConflict {
		t.Fatalf("second respond status = %d, want 409", recAns2.Code)
	}

	select {
	case out := <-doneCh:
		if strings.HasPrefix(out, "ERR:") {
			t.Fatalf("ask_user failed: %s", out)
		}
		var parsed struct {
			Status  string         `json:"status"`
			Answers map[string]any `json:"answers"`
		}
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("unmarshal ask_user output: %v", err)
		}
		if parsed.Status != "answered" || parsed.Answers["deploy_env"] != "staging" {
			t.Fatalf("unexpected ask_user output: %+v", parsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ask_user did not unblock after REST respond")
	}

	// 2. pending_question_respond refuses policy decisions (d_*) and secret requests (sr_*).
	respondTool := &pendingQuestionRespondTool{server: h.srv, threadID: tid}
	for _, badID := range []string{"d_1_deadbeef", "sr_1_deadbeef"} {
		badRes := respondTool.Execute(map[string]any{
			"requestId": badID,
			"answers":   map[string]any{"q": "approve"},
		})
		if badRes.Error == "" || !strings.Contains(badRes.Error, "not a pending user question") {
			t.Fatalf("expected refusal for %s, got: %+v", badID, badRes)
		}
	}

	// 3. Timeout settles to timed_out cleanly.
	toRes := askTool.Execute(map[string]any{
		"questions": `[{"id":"q_to","question":"Quick?"}]`,
		"timeoutMs": 60,
	})
	if toRes.Error != "" {
		t.Fatalf("timeout ask_user err: %s", toRes.Error)
	}
	var toOut struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal([]byte(toRes.Output), &toOut)
	if toOut.Status != storepkg.QuestionStatusTimedOut {
		t.Fatalf("timeout status = %q, want timed_out", toOut.Status)
	}

	// 4. Restart recovery settles orphaned pending user_questions to expired.
	orphan, err := h.srv.store.CreateUserQuestion(storepkg.UserQuestion{
		ThreadID:      tid,
		SessionID:     "s_old",
		QuestionsJSON: `[{"id":"q_rec","question":"Orphaned?"}]`,
		ExpiresAt:     time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("seed orphan question: %v", err)
	}
	h.srv.settleUserQuestionsOnRecovery()
	gotOrphan, ok := h.srv.store.GetUserQuestion(orphan.ID)
	if !ok || gotOrphan.Status != storepkg.QuestionStatusExpired {
		t.Fatalf("recovered orphan = %+v (ok=%v), want expired", gotOrphan, ok)
	}

	// 5. Archiving a thread cancels pending questions immediately and unblocks ask_user.
	archDone := make(chan string, 1)
	go func() {
		r := askTool.Execute(map[string]any{
			"questions": `[{"id":"q_arch","question":"Before archive?"}]`,
		})
		archDone <- r.Output
	}()
	waitPendingQuestions(t, h.srv, tid, 1)
	recArch := reqRaw(t, h, http.MethodPost, "/api/v1/threads/"+tid+"/archive", nil)
	if recArch.Code != http.StatusOK {
		t.Fatalf("archive status = %d: %s", recArch.Code, recArch.Body.String())
	}
	select {
	case out := <-archDone:
		var parsed struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal([]byte(out), &parsed)
		if parsed.Status != storepkg.QuestionStatusCancelled {
			t.Fatalf("archive unblock status = %q, want cancelled", parsed.Status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ask_user did not unblock when thread was archived")
	}
}

// --- MCP schema exposure --------------------------------------------------------

// TestInteropMCPSchemasExposeOptionalParameters verifies that the MCP
// tools/list schemas declare every documented optional argument as a property
// while keeping only the genuinely required ones in `required`.
func TestInteropMCPSchemasExposeOptionalParameters(t *testing.T) {
	reg := toolpkg.NewRegistry()
	reg.Register(&threadListTool{})
	reg.Register(&threadReadTool{})
	reg.Register(&threadSendTool{})
	reg.Register(&threadWaitTool{})
	reg.Register(&threadInterruptTool{})
	reg.Register(&askUserTool{})
	reg.Register(&pendingQuestionListTool{})
	reg.Register(&pendingQuestionRespondTool{})

	schemas := map[string]map[string]any{}
	for _, ts := range mcpToolSchemas(reg) {
		schemas[ts["name"].(string)] = obj(ts, "inputSchema")
	}
	if len(schemas) != 8 {
		t.Fatalf("expected 8 tool schemas, got %d", len(schemas))
	}

	// thread_read: view/afterTurn/limit/maxCharsPerItem optional, threadId required.
	read := schemas[threadReadToolName]
	if _, ok := read["properties"].(map[string]any); !ok {
		t.Fatalf("thread_read properties missing: %v", read)
	}
	props, _ := read["properties"].(map[string]any)
	for _, k := range []string{"view", "afterTurn", "limit", "maxCharsPerItem"} {
		if _, ok := props[k]; !ok {
			t.Errorf("thread_read schema missing optional property %q: %v", k, props)
		}
	}
	if req, _ := read["required"].([]string); len(req) != 1 || req[0] != "threadId" {
		t.Errorf("thread_read required = %v, want exactly [threadId]", read["required"])
	}

	// thread_list: every documented filter optional, nothing required.
	list := schemas[threadListToolName]
	props, _ = list["properties"].(map[string]any)
	for _, k := range []string{"projectId", "includeSubagents", "includeActiveSubagents", "archived", "statuses", "titleContains", "limit"} {
		if _, ok := props[k]; !ok {
			t.Errorf("thread_list schema missing optional property %q", k)
		}
	}
	if _, ok := list["required"]; ok {
		t.Errorf("thread_list must not declare any required parameter: %v", list["required"])
	}

	// thread_send: mode + clientRequestId optional on top of the required pair.
	send := schemas[threadSendToolName]
	props, _ = send["properties"].(map[string]any)
	for _, k := range []string{"threadId", "message", "mode", "clientRequestId"} {
		if _, ok := props[k]; !ok {
			t.Errorf("thread_send schema missing property %q", k)
		}
	}
	if req, _ := send["required"].([]string); len(req) != 2 || req[0] != "message" || req[1] != "threadId" {
		t.Errorf("thread_send required = %v, want [message threadId]", send["required"])
	}

	// thread_wait: timeoutMs optional next to the required threadId.
	wait := schemas[threadWaitToolName]
	props, _ = wait["properties"].(map[string]any)
	if _, ok := props["timeoutMs"]; !ok {
		t.Errorf("thread_wait schema missing optional property timeoutMs")
	}
	if req, _ := wait["required"].([]string); len(req) != 1 || req[0] != "threadId" {
		t.Errorf("thread_wait required = %v, want [threadId]", wait["required"])
	}

	// ask_user: timeoutMs + clientRequestId optional next to questions.
	ask := schemas[askUserToolName]
	props, _ = ask["properties"].(map[string]any)
	for _, k := range []string{"questions", "timeoutMs", "clientRequestId"} {
		if _, ok := props[k]; !ok {
			t.Errorf("ask_user schema missing property %q", k)
		}
	}
	if req, _ := ask["required"].([]string); len(req) != 1 || req[0] != "questions" {
		t.Errorf("ask_user required = %v, want [questions]", ask["required"])
	}

	// pending_question_list: threadId optional, nothing required.
	pql := schemas[pendingQuestionListToolName]
	props, _ = pql["properties"].(map[string]any)
	if _, ok := props["threadId"]; !ok {
		t.Errorf("pending_question_list schema missing optional property threadId")
	}
	if _, ok := pql["required"]; ok {
		t.Errorf("pending_question_list must not declare any required parameter: %v", pql["required"])
	}

	// pending_question_respond: threadId optional next to the required pair.
	pqr := schemas[pendingQuestionRespondToolName]
	props, _ = pqr["properties"].(map[string]any)
	for _, k := range []string{"requestId", "answers", "threadId"} {
		if _, ok := props[k]; !ok {
			t.Errorf("pending_question_respond schema missing property %q", k)
		}
	}
	if req, _ := pqr["required"].([]string); len(req) != 2 || req[0] != "answers" || req[1] != "requestId" {
		t.Errorf("pending_question_respond required = %v, want [answers requestId]", pqr["required"])
	}
}

// TestThreadReadViewActivityEndToEnd: thread_read with view=activity returns
// the turn's live tool lines so an orchestrator can see a subagent's running
// tool calls.
func TestThreadReadViewActivityEndToEnd(t *testing.T) {
	h := newInteropTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestChatCompletion(w, "done")
	}))
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")

	tA := h.createThread(pid, map[string]any{"title": "Reader"})
	tB := h.createThread(pid, map[string]any{"title": "Worker"})
	idA, idB := str(tA, "id"), str(tB, "id")

	// Send a message to B so a turn exists, then settle.
	sendRes := (&threadSendTool{server: h.srv, threadID: idA, ctx: context.Background()}).Execute(map[string]any{
		"threadId": idB, "message": "run something",
	})
	if sendRes.Error != "" {
		t.Fatalf("thread_send error: %s", sendRes.Error)
	}
	waitThreadSettled(t, h.srv, idB)

	turns := h.srv.store.ListTurns(idB)
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn on B, got %d", len(turns))
	}
	// Record a session + a tool_start/tool_end pair on that turn so the
	// activity view has live tool lines to surface.
	sid := "s_act_1"
	if err := h.srv.store.SetTurnSession(turns[0].ID, sid); err != nil {
		t.Fatalf("SetTurnSession: %v", err)
	}
	for _, kind := range []string{"tool_start", "tool_end"} {
		if _, err := h.srv.store.AppendEvent(storepkg.Event{
			ThreadID:  &idB,
			SessionID: &sid,
			Kind:      kind,
			Payload:   json.RawMessage(`{"tool":"exec","command":"echo hi"}`),
		}); err != nil {
			t.Fatalf("AppendEvent %s: %v", kind, err)
		}
	}

	readTool := &threadReadTool{server: h.srv}
	// The default messages view carries no toolLines at all.
	msgRes := readTool.Execute(map[string]any{"threadId": idB})
	if msgRes.Error != "" {
		t.Fatalf("thread_read messages error: %s", msgRes.Error)
	}
	var msgOut struct {
		Turns []map[string]json.RawMessage `json:"turns"`
	}
	if err := json.Unmarshal([]byte(msgRes.Output), &msgOut); err != nil {
		t.Fatalf("unmarshal msgOut: %v", err)
	}
	if len(msgOut.Turns) != 1 {
		t.Fatalf("expected 1 turn in messages view, got %d", len(msgOut.Turns))
	}
	if _, ok := msgOut.Turns[0]["toolLines"]; ok {
		t.Fatalf("messages view must not carry toolLines: %v", msgOut.Turns[0])
	}

	// The activity view surfaces the tool lines (and honors the optional knobs).
	actRes := readTool.Execute(map[string]any{"threadId": idB, "view": "activity", "afterTurn": 0, "limit": 10, "maxCharsPerItem": 5000})
	if actRes.Error != "" {
		t.Fatalf("thread_read activity error: %s", actRes.Error)
	}
	var actOut struct {
		View       string `json:"view"`
		TotalTurns int    `json:"totalTurns"`
		Turns      []struct {
			ToolLines []struct {
				Kind    string `json:"kind"`
				Payload string `json:"payload"`
			} `json:"toolLines"`
		} `json:"turns"`
	}
	if err := json.Unmarshal([]byte(actRes.Output), &actOut); err != nil {
		t.Fatalf("unmarshal actOut: %v", err)
	}
	if actOut.View != "activity" || actOut.TotalTurns != 1 || len(actOut.Turns) != 1 {
		t.Fatalf("unexpected activity view: %+v", actOut)
	}
	if len(actOut.Turns[0].ToolLines) != 2 {
		t.Fatalf("expected 2 tool lines, got %+v", actOut.Turns[0].ToolLines)
	}
	if actOut.Turns[0].ToolLines[0].Kind != "tool_start" || actOut.Turns[0].ToolLines[1].Kind != "tool_end" {
		t.Fatalf("tool line kinds = %q,%q", actOut.Turns[0].ToolLines[0].Kind, actOut.Turns[0].ToolLines[1].Kind)
	}
	if !strings.Contains(actOut.Turns[0].ToolLines[0].Payload, "echo hi") {
		t.Fatalf("tool line payload missing: %q", actOut.Turns[0].ToolLines[0].Payload)
	}

	// afterTurn pagination past the last turn returns nothing but stays valid.
	pageRes := readTool.Execute(map[string]any{"threadId": idB, "view": "activity", "afterTurn": 5})
	if pageRes.Error != "" {
		t.Fatalf("thread_read paged error: %s", pageRes.Error)
	}
	var pageOut struct {
		Turns   []json.RawMessage `json:"turns"`
		HasMore bool              `json:"hasMore"`
	}
	if err := json.Unmarshal([]byte(pageRes.Output), &pageOut); err != nil {
		t.Fatalf("unmarshal pageOut: %v", err)
	}
	if len(pageOut.Turns) != 0 || pageOut.HasMore {
		t.Fatalf("afterTurn=5 past the end should be empty: %+v", pageOut)
	}
}

// TestThreadSendResolvesTomteID: thread_send accepts a standing Tomte's
// tomte_* ID and delivers to that Tomte's backing thread_id, while every
// existing rule still runs against the resolved thread (self-send refusal,
// privilege ceiling, archive conflict) and the not-found error names the id.
func TestThreadSendResolvesTomteID(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "ack from tomte"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")

	tA := h.createThread(pid, map[string]any{"title": "Orchestrator Alpha"})
	idA := str(tA, "id")

	// A standing Tomte whose backing thread is a plain thread.
	tomteTh := h.createThread(pid, map[string]any{"title": "Oracle's Thread"})
	tid := str(tomteTh, "id")
	tm, err := h.srv.store.CreateTomte(storepkg.Tomte{
		ID: "tomte_6_df7bc90c", Name: "Oracle", Role: "Watcher", ThreadID: tid,
	})
	if err != nil {
		t.Fatalf("CreateTomte: %v", err)
	}
	if tm.ThreadID != tid {
		t.Fatalf("tomte thread = %q, want %q", tm.ThreadID, tid)
	}

	sendTool := &threadSendTool{server: h.srv, threadID: idA, ctx: context.Background()}

	// 1. The Tomte ID resolves to the backing thread: the send starts a turn
	// there, and the durable record names the resolved thread.
	sendRes := sendTool.Execute(map[string]any{"threadId": tm.ID, "message": "report status"})
	if sendRes.Error != "" {
		t.Fatalf("thread_send with tomte id: %s", sendRes.Error)
	}
	var sendOut map[string]any
	if err := json.Unmarshal([]byte(sendRes.Output), &sendOut); err != nil {
		t.Fatalf("unmarshal sendOut: %v", err)
	}
	if sendOut["delivery"] != "started" || sendOut["targetThreadId"] != tid {
		t.Fatalf("send did not resolve to the backing thread: %+v", sendOut)
	}
	waitThreadSettled(t, h.srv, tid)
	if turns := h.srv.store.ListTurns(tid); len(turns) != 1 {
		t.Fatalf("expected 1 turn on the backing thread, got %d", len(turns))
	}

	// 2. Idempotency still works through the resolved id: a duplicate
	// clientRequestId with the same message is an idempotent hit, no second
	// turn.
	dupRes := sendTool.Execute(map[string]any{"threadId": tm.ID, "message": "report status", "clientRequestId": "send-tomte-1"})
	if dupRes.Error != "" {
		t.Fatalf("first clientRequestId send: %s", dupRes.Error)
	}
	waitThreadSettled(t, h.srv, tid)
	dup2 := sendTool.Execute(map[string]any{"threadId": tm.ID, "message": "report status", "clientRequestId": "send-tomte-1"})
	if dup2.Error != "" {
		t.Fatalf("duplicate send: %s", dup2.Error)
	}
	var dup2Out map[string]any
	_ = json.Unmarshal([]byte(dup2.Output), &dup2Out)
	if dup2Out["idempotent"] != true {
		t.Fatalf("expected idempotent hit through the tomte id, got %+v", dup2Out)
	}
	if turns := h.srv.store.ListTurns(tid); len(turns) != 2 {
		t.Fatalf("expected 2 turns (first send + cid send), got %d", len(turns))
	}

	// 3. Privilege ceiling still runs against the resolved thread: a managed
	// caller may not send to the Tomte's unmanaged backing thread.
	tUnm := h.createThread(pid, map[string]any{"title": "Unmanaged Worker"})
	idUnm := str(tUnm, "id")
	if rec := reqRaw(t, h, http.MethodPatch, "/api/v1/threads/"+idUnm, map[string]any{"access_mode": "unmanaged"}); rec.Code != http.StatusOK {
		t.Fatalf("PATCH access_mode unmanaged: %d %s", rec.Code, rec.Body.String())
	}
	tmUnm, err := h.srv.store.CreateTomte(storepkg.Tomte{
		Name: "Vard", Role: "Escalated", ThreadID: idUnm,
	})
	if err != nil {
		t.Fatalf("CreateTomte unmanaged: %v", err)
	}
	esc := sendTool.Execute(map[string]any{"threadId": tmUnm.ID, "message": "escalate?"})
	if esc.Error == "" || !strings.Contains(esc.Error, "privilege escalation refused") {
		t.Fatalf("expected privilege refusal through the tomte id, got: %+v", esc)
	}

	// 4. Archive conflict still runs against the resolved thread.
	if err := h.srv.store.ArchiveThread(tid); err != nil {
		t.Fatalf("ArchiveThread: %v", err)
	}
	arch := sendTool.Execute(map[string]any{"threadId": tm.ID, "message": "still there?"})
	if arch.Error == "" || !strings.Contains(arch.Error, "is archived") {
		t.Fatalf("expected archived conflict through the tomte id, got: %+v", arch)
	}

	// 5. Self-send refusal still runs against the resolved thread.
	selfTool := &threadSendTool{server: h.srv, threadID: tid, ctx: context.Background()}
	self := selfTool.Execute(map[string]any{"threadId": tm.ID, "message": "talk to myself"})
	if self.Error == "" || !strings.Contains(self.Error, "cannot target the calling thread") {
		t.Fatalf("expected self-send refusal through the tomte id, got: %+v", self)
	}

	// 6. A tomte_* id that matches nothing is a clear not-found naming the id.
	miss := sendTool.Execute(map[string]any{"threadId": "tomte_9_nope", "message": "anyone?"})
	if miss.Error == "" || !strings.Contains(miss.Error, "tomte_9_nope") || !strings.Contains(miss.Error, "not found") {
		t.Fatalf("expected clear not-found for unknown tomte id, got: %+v", miss)
	}

	// 7. A tomte row without a backing thread is also a clear not-found.
	tmCold, err := h.srv.store.CreateTomte(storepkg.Tomte{Name: "Cold", Role: "Never started"})
	if err != nil {
		t.Fatalf("CreateTomte cold: %v", err)
	}
	cold := sendTool.Execute(map[string]any{"threadId": tmCold.ID, "message": "wake up?"})
	if cold.Error == "" || !strings.Contains(cold.Error, tmCold.ID) || !strings.Contains(cold.Error, "not found") {
		t.Fatalf("expected clear not-found for an unstarted tomte, got: %+v", cold)
	}
}

// TestTomteSendPolicyScopeResolvesTomteIDs: the policy layer sees the same
// thread a tomte_* target resolves to. Without resolution the ThreadProject
// closure missed on a tomte_* ID and returned "" — and heldProject("") never
// holds — so a Tomte could bypass tomte.project.outside_scope by passing its
// target's Tomte ID instead of the thread ID. With resolution, a same-project
// tomte_* ID classifies free (standard mode: interop.same_project) and a
// cross-project tomte_* ID is held exactly like the raw thread ID.
func TestTomteSendPolicyScopeResolvesTomteIDs(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0, scriptedReply{content: "ack"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	projA := h.openProject(repo, nil)
	pidA := str(projA, "id")
	// A second, distinct project so cross-project holds are testable.
	repoB := newCommittedRepo(t)
	projB := h.openProject(repoB, nil)
	pidB := str(projB, "id")

	// Project A: the Tomte and its in-scope thread.
	tmA, err := h.srv.store.CreateTomte(storepkg.Tomte{
		ID: "tomte_scope_a", Name: "ScopeA", Role: "r",
		AutonomyLevel: storepkg.TomteAutonomyTrusted,
		ProjectIDs:    []string{pidA},
	})
	if err != nil {
		t.Fatalf("CreateTomte A: %v", err)
	}
	tmAID := tmA.ID
	tmATh, err := h.srv.createTomteThread(context.Background(), tmA, "ScopeA backing")
	if err != nil {
		t.Fatalf("createTomteThread A: %v", err)
	}
	tmA.ThreadID = tmATh.ID
	if _, err := h.srv.store.UpdateTomte(tmA); err != nil {
		t.Fatalf("UpdateTomte A: %v", err)
	}
	// Trusted Tomte => unmanaged backing thread (the store row createTomteThread
	// builds does not apply the autonomy selector; patch it as the create path
	// does through patchThread).
	unm := "unmanaged"
	if _, err := h.srv.patchThread(context.Background(), tmATh.ID, patchThreadRequest{AccessMode: &unm}); err != nil {
		t.Fatalf("patchThread A: %v", err)
	}
	if thA, okA := h.srv.store.GetThread(tmATh.ID); !okA || thA.AccessMode != modeUnmanaged {
		t.Fatalf("tomte backing thread mode = %+v (found=%v), want unmanaged", thA, okA)
	}

	// Project B: a plain unmanaged thread (so the managed caller's privilege
	// ceiling does not mask the policy hold under test) and a Tomte of its own.
	thB := h.createThread(pidB, map[string]any{"title": "Foreign Thread"})
	thBID := str(thB, "id")
	if rec := reqRaw(t, h, http.MethodPatch, "/api/v1/threads/"+thBID, map[string]any{"access_mode": "unmanaged"}); rec.Code != http.StatusOK {
		t.Fatalf("PATCH access_mode unmanaged: %d %s", rec.Code, rec.Body.String())
	}
	tmB, err := h.srv.store.CreateTomte(storepkg.Tomte{
		ID: "tomte_scope_b", Name: "ScopeB", Role: "r",
		AutonomyLevel: storepkg.TomteAutonomyTrusted,
		ProjectIDs:    []string{pidB},
	})
	if err != nil {
		t.Fatalf("CreateTomte B: %v", err)
	}
	tmBID := tmB.ID
	tmBTh, err := h.srv.createTomteThread(context.Background(), tmB, "ScopeB backing")
	if err != nil {
		t.Fatalf("createTomteThread B: %v", err)
	}
	tmB.ThreadID = tmBTh.ID
	if _, err := h.srv.store.UpdateTomte(tmB); err != nil {
		t.Fatalf("UpdateTomte B: %v", err)
	}
	if _, err := h.srv.patchThread(context.Background(), tmBTh.ID, patchThreadRequest{AccessMode: &unm}); err != nil {
		t.Fatalf("patchThread B: %v", err)
	}

	// The closures under test, built the way sessions.go/tomtes.go build them.
	tomteScope := h.srv.tomtePolicyScopeFor(tmA)
	threadProject := tomteScope.ThreadProject
	sameProject := func(tid string) bool {
		target, ok := h.srv.store.GetThread(h.srv.resolveThreadSendTarget(tid))
		return ok && target.ProjectID == pidA
	}

	// 1. ThreadProject resolves a tomte_* ID to its project: the closure the
	// Tomte scope is wired with now holds foreign targets by Tomte ID, too.
	if got := threadProject(tmBID); got != pidB {
		t.Fatalf("ThreadProject(tomte of project B) = %q, want %q", got, pidB)
	}
	if got := threadProject(tmATh.ID); got != pidA {
		t.Fatalf("ThreadProject(thread of project A) = %q, want %q", got, pidA)
	}
	if got := threadProject("tomte_9_nope"); got != "" {
		t.Fatalf("ThreadProject(unknown) = %q, want \"\"", got)
	}

	// 2. Unmanaged Tomte scoped to project A: a cross-project send is held
	// with tomte.project.outside_scope whether addressed by the raw thread ID
	// or by the Tomte's own ID.
	p := tomteScopedPolicy(modeUnmanaged, tomteScope)
	for _, tc := range []struct{ label, tid string }{
		{"foreign thread id", thBID},
		{"foreign tomte id", tmBID},
	} {
		tier, rule, reason := classifyScoped(p, threadSendToolName, map[string]any{"threadId": tc.tid, "message": "hi"})
		if tier != tierHeld || rule != "tomte.project.outside_scope" || !strings.Contains(reason, pidB) {
			t.Errorf("unmanaged send to %s = %s/%s/%q, want held/tomte.project.outside_scope/%s",
				tc.label, tier, rule, reason, pidB)
		}
	}

	// 3. Standard mode: sameProject resolves a same-project tomte_* ID as
	// same-project (tierFree / interop.same_project), while a cross-project
	// tomte_* ID is still held interop.cross_project.
	sp := newTieredPolicy(nil, tmATh.ID, "s1", modeStandard, "/ws", nil, nil, nil)
	sp.setSameProjectCheck(sameProject)
	sp.setTomteScope(tomteScope)
	if tier, rule, _ := classifyScoped(sp, threadSendToolName, map[string]any{"threadId": tmATh.ID, "message": "hi"}); tier != tierFree || rule != "interop.same_project" {
		t.Errorf("standard same-project thread id = %s/%s, want free/interop.same_project", tier, rule)
	}
	if tier, rule, _ := classifyScoped(sp, threadSendToolName, map[string]any{"threadId": tmAID, "message": "hi"}); tier != tierFree || rule != "interop.same_project" {
		t.Errorf("standard same-project tomte id = %s/%s, want free/interop.same_project", tier, rule)
	}
	if tier, rule, _ := classifyScoped(sp, threadSendToolName, map[string]any{"threadId": tmBID, "message": "hi"}); tier != tierHeld || rule != "interop.cross_project" {
		t.Errorf("standard cross-project tomte id = %s/%s, want held/interop.cross_project", tier, rule)
	}
	if tier, rule, _ := classifyScoped(sp, threadSendToolName, map[string]any{"threadId": thBID, "message": "hi"}); tier != tierHeld || rule != "interop.cross_project" {
		t.Errorf("standard cross-project thread id = %s/%s, want held/interop.cross_project", tier, rule)
	}
}

// TestThreadReadSurfacesStopReason: thread_read's turn entries carry the
// persisted stop_reason as "stopReason" when set (so a Tomte inspecting a
// stopped peer can tell server_restart from stopped_by_operator) and omit
// the key otherwise.
func TestThreadReadSurfacesStopReason(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "ok"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")

	th := h.createThread(pid, map[string]any{"title": "Subject"})
	tid := str(th, "id")

	// A finished turn with no stop reason, and a stopped one with one.
	if _, err := h.srv.startTurn(context.Background(), tid, "first", "", "", nil); err != nil {
		t.Fatalf("startTurn: %v", err)
	}
	waitThreadSettled(t, h.srv, tid)
	turns := h.srv.store.ListTurns(tid)
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	finished := turns[0]
	finished.State = "finished"
	finished.StopReason = nil
	if err := h.srv.store.UpdateTurn(finished); err != nil {
		t.Fatalf("UpdateTurn plain: %v", err)
	}
	stopped := finished
	stopped.State = "stopped"
	stopped.StopReason = ptrStr("server_restart")
	stopped, err := h.srv.store.CreateTurn(stopped)
	if err != nil {
		t.Fatalf("CreateTurn stopped: %v", err)
	}

	readTool := &threadReadTool{server: h.srv}
	res := readTool.Execute(map[string]any{"threadId": tid, "view": "activity"})
	if res.Error != "" {
		t.Fatalf("thread_read: %s", res.Error)
	}
	var out struct {
		Turns []struct {
			ID         string  `json:"id"`
			StopReason *string `json:"stopReason"`
		} `json:"turns"`
	}
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	byID := map[string]*string{}
	for _, tr := range out.Turns {
		byID[tr.ID] = tr.StopReason
	}
	if v, ok := byID[finished.ID]; !ok || v != nil {
		t.Fatalf("turn without stop reason: got %v (present=%v), want absent", v, ok)
	}
	if v, ok := byID[stopped.ID]; !ok || v == nil || *v != "server_restart" {
		t.Fatalf("stopped turn stopReason = %v (present=%v), want \"server_restart\"", v, ok)
	}
}
