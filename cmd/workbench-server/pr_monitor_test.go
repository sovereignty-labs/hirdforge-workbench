package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

func boolPtrT(b bool) *bool { return &b }

type scriptedForge struct {
	mu       sync.Mutex
	cred     bool
	snap     scmspkg.PullSnapshot
	snapErr  error
	polls    int
	byNumber map[int]scmspkg.PullSnapshot
}

func (f *scriptedForge) Name() string                                         { return "gitea" }
func (f *scriptedForge) Reachable(ctx context.Context, repoURL string) error  { return nil }
func (f *scriptedForge) Clone(ctx context.Context, repoURL, dir string) error { return nil }
func (f *scriptedForge) GitHTTPHeader(ctx context.Context, repoURL string) (string, error) {
	return "", nil
}
func (f *scriptedForge) HasCredential(ctx context.Context, repoURL string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cred, nil
}
func (f *scriptedForge) GetViewer(ctx context.Context, repoURL string) (string, error) {
	return "", nil
}
func (f *scriptedForge) ListPulls(ctx context.Context, repoURL string) ([]scmspkg.Pull, error) {
	return nil, nil
}
func (f *scriptedForge) CreatePull(ctx context.Context, repoURL string, req scmspkg.PullRequest) (scmspkg.Pull, error) {
	return scmspkg.Pull{Number: 18, Title: req.Title, State: "open", WebURL: repoURL + "/pulls/18"}, nil
}
func (f *scriptedForge) GetPullSnapshot(ctx context.Context, repoURL string, number int) (scmspkg.PullSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.polls++
	if f.snapErr != nil {
		return scmspkg.PullSnapshot{}, f.snapErr
	}
	if f.byNumber != nil {
		if s, ok := f.byNumber[number]; ok {
			return s, nil
		}
	}
	s := f.snap
	if s.Number == 0 {
		s.Number = number
	}
	if s.WebURL == "" {
		s.WebURL = fmt.Sprintf("%s/pulls/%d", repoURL, number)
	}
	return s, nil
}

func (f *scriptedForge) setSnapshot(s scmspkg.PullSnapshot, err error) {
	f.mu.Lock()
	f.snap = s
	f.snapErr = err
	f.mu.Unlock()
}

func waitTurnCount(t *testing.T, srv *Server, threadID string, want int) []storepkg.Turn {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		turns := srv.store.ListTurns(threadID)
		if len(turns) >= want {
			return turns
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("thread %s never reached %d turns (have %d)", threadID, want, len(srv.store.ListTurns(threadID)))
	return nil
}

func waitAllTurnsFinished(t *testing.T, srv *Server, threadID string, wantCount int) []storepkg.Turn {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		turns := srv.store.ListTurns(threadID)
		if len(turns) >= wantCount {
			allDone := true
			for _, tr := range turns {
				if tr.State == "running" {
					allDone = false
					break
				}
			}
			if allDone {
				return turns
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("turns on thread %s did not finish: %+v", threadID, srv.store.ListTurns(threadID))
	return nil
}

func TestPRLinkListAndOpenAutoLink(t *testing.T) {
	h := newTestServerWith(t, nil)
	forge := &scriptedForge{
		cred: true,
		snap: scmspkg.PullSnapshot{
			Number:    18,
			WebURL:    "https://git.example.com/acme/workbench/pulls/18",
			Title:     "P11 async sub-agents",
			State:     "open",
			Mergeable: boolPtrT(true),
			HeadRef:   "p11/async-subagents",
			HeadSHA:   "1f7452e",
			BaseRef:   "main",
			CIState:   "success",
		},
	}
	h.srv.forge = forge

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "pr link test"})
	tid := str(th, "id")

	// Thread starts in inbox with 0 watched PRs.
	if str(th, "attention_state") != storepkg.AttentionInbox {
		t.Fatalf("initial attention_state = %q, want inbox", str(th, "attention_state"))
	}

	// Tool: link_pull_request is idempotent.
	linkTool := &linkPullRequestTool{server: h.srv, threadID: tid}
	listTool := &listThreadPullRequestsTool{server: h.srv, threadID: tid}
	unlinkTool := &unlinkPullRequestTool{server: h.srv, threadID: tid}

	r1 := linkTool.Execute(map[string]interface{}{"url": "https://git.example.com/acme/workbench/pulls/18"})
	if r1.Error != "" {
		t.Fatalf("link_pull_request 1 error: %s", r1.Error)
	}
	var out1 map[string]any
	if err := json.Unmarshal([]byte(r1.Output), &out1); err != nil {
		t.Fatalf("decode link output: %v", err)
	}
	if out1["already_linked"] != false || out1["title"] != "P11 async sub-agents" || out1["ci_state"] != "success" {
		t.Fatalf("unexpected link 1 output: %+v", out1)
	}
	prID := out1["pr_id"].(string)

	r2 := linkTool.Execute(map[string]interface{}{"url": "https://GIT.EXAMPLE.COM/acme/workbench/pulls/18/files"})
	if r2.Error != "" {
		t.Fatalf("link_pull_request 2 error: %s", r2.Error)
	}
	var out2 map[string]any
	_ = json.Unmarshal([]byte(r2.Output), &out2)
	if out2["already_linked"] != true || out2["pr_id"] != prID {
		t.Fatalf("second link should dedupe to %s: %+v", prID, out2)
	}

	// Tool + REST list agree.
	lr := listTool.Execute(nil)
	if lr.Error != "" || !strings.Contains(lr.Output, prID) {
		t.Fatalf("list_thread_pull_requests: err=%q out=%q", lr.Error, lr.Output)
	}
	code, restList := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/pulls", nil)
	if code != http.StatusOK || str(restList, "attention_state") != storepkg.AttentionInbox {
		t.Fatalf("GET /pulls = %d %+v", code, restList)
	}
	pulls, _ := restList["pulls"].([]any)
	if len(pulls) != 1 {
		t.Fatalf("REST pulls count = %d, want 1", len(pulls))
	}

	// Unlink via tool.
	ur := unlinkTool.Execute(map[string]interface{}{"url": "https://git.example.com/acme/workbench/pulls/18"})
	if ur.Error != "" {
		t.Fatalf("unlink_pull_request error: %s", ur.Error)
	}
	if got := h.srv.store.ListThreadPullRequests(tid); len(got) != 0 {
		t.Fatalf("linked PRs after unlink = %d, want 0", len(got))
	}

	// autoLinkOpenedPull (called by open-pull-request) registers PR automatically in unwatched state.
	h.srv.autoLinkOpenedPull(tid, "https://git.example.com/acme/workbench", scmspkg.Pull{
		Number: 22,
		Title:  "Auto-linked feature",
		State:  "open",
		WebURL: "https://git.example.com/acme/workbench/pulls/22",
	})
	linked := h.srv.store.ListThreadPullRequests(tid)
	if len(linked) != 1 || linked[0].Number != 22 || linked[0].WatchState != storepkg.PRWatchUnwatched {
		t.Fatalf("auto-linked PR = %+v, want #22 unwatched", linked)
	}
}

func TestPRWatchBaselineNoFalseFireAndChecksWake(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "Saw CI pass on PR #18."})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	var clkMu sync.Mutex
	curTime := time.Date(2026, 11, 21, 5, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		curTime = curTime.Add(d)
		clkMu.Unlock()
	}

	h.srv.prMonitorMu.Lock()
	h.srv.prCfgOverride = prMonitorConfig{
		pollInterval: 30 * time.Second,
		wakeCooldown: 60 * time.Second,
		nowFn:        nowFn,
	}
	h.srv.prMonitorMu.Unlock()

	forge := &scriptedForge{
		cred: true,
		snap: scmspkg.PullSnapshot{
			Number:       18,
			WebURL:       "https://git.example.com/acme/workbench/pulls/18",
			Title:        "P11 async sub-agents",
			State:        "open",
			Mergeable:    boolPtrT(true),
			HeadRef:      "p11/async-subagents",
			HeadSHA:      "1f7452e",
			BaseRef:      "main",
			CIState:      "pending",
			MaxCommentID: 10,
			CommentCount: 1,
			Comments:     []scmspkg.PullComment{{ID: 10, Author: "kit", Body: "pre-existing", Kind: "comment"}},
			Checks:       []scmspkg.CheckStatus{{Context: "ci / build-scan", Status: "pending"}},
		},
	}
	h.srv.forge = forge

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "watch checks"})
	tid := str(th, "id")

	watchTool := &watchPullRequestTool{server: h.srv, threadID: tid}
	unwatchTool := &unwatchPullRequestTool{server: h.srv, threadID: tid}

	wr := watchTool.Execute(map[string]interface{}{"url": "https://git.example.com/acme/workbench/pulls/18"})
	if wr.Error != "" {
		t.Fatalf("watch_pull_request error: %s", wr.Error)
	}
	var wOut map[string]any
	_ = json.Unmarshal([]byte(wr.Output), &wOut)
	if wOut["watch_state"] != storepkg.PRWatchWatching || wOut["attention_state"] != storepkg.AttentionWatching {
		t.Fatalf("watch output = %+v", wOut)
	}
	prID := wOut["pr_id"].(string)

	// Thread GET now shows attention_state = watching, watched_pr_count = 1.
	code, gotTh := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid, nil)
	if code != http.StatusOK || str(gotTh, "attention_state") != storepkg.AttentionWatching || gotTh["watched_pr_count"] != float64(1) {
		t.Fatalf("GET thread while watching = %d %+v", code, gotTh)
	}

	// Polling identical snapshot after 30s must NOT false-fire any wake.
	advance(31 * time.Second)
	h.srv.pollDuePRsOnce(context.Background())
	if wakes := h.srv.store.ListThreadPRWakes(tid); len(wakes) != 0 {
		t.Fatalf("expected 0 wakes on unchanged baseline, got %+v", wakes)
	}

	// Now CI finishes -> success.
	forge.setSnapshot(scmspkg.PullSnapshot{
		Number:       18,
		WebURL:       "https://git.example.com/acme/workbench/pulls/18",
		Title:        "P11 async sub-agents",
		State:        "open",
		Mergeable:    boolPtrT(true),
		HeadRef:      "p11/async-subagents",
		HeadSHA:      "1f7452e",
		BaseRef:      "main",
		CIState:      "success",
		MaxCommentID: 10,
		CommentCount: 1,
		Comments:     []scmspkg.PullComment{{ID: 10, Author: "kit", Body: "pre-existing", Kind: "comment"}},
		Checks:       []scmspkg.CheckStatus{{Context: "ci / build-scan", Status: "success", Description: "Successful in 2m45s", TargetURL: "https://git.example.com/runs/1"}},
	}, nil)

	advance(31 * time.Second)
	h.srv.pollDuePRsOnce(context.Background())

	turns := waitAllTurnsFinished(t, h.srv, tid, 1)
	if len(turns) != 1 || turns[0].State != "finished" {
		t.Fatalf("expected 1 finished wake turn, got %+v", turns)
	}
	wakes := h.srv.store.ListThreadPRWakes(tid)
	if len(wakes) != 1 || wakes[0].State != storepkg.PRWakeDispatched || wakes[0].TurnID == nil || *wakes[0].TurnID != turns[0].ID {
		t.Fatalf("unexpected wakes: %+v", wakes)
	}
	msgs := h.srv.store.ListMessages(tid)
	if len(msgs) < 2 || !strings.Contains(msgs[0].Text, "[PR Monitor Wake]") || !strings.Contains(msgs[0].Text, "ci / build-scan: success") {
		t.Fatalf("wake transcript missing evidence: %+v", msgs)
	}

	// §7.5: PR stays watching after a non-terminal wake.
	prRow, _ := h.srv.store.GetThreadPullRequest(prID)
	if prRow.WatchState != storepkg.PRWatchWatching {
		t.Fatalf("watch_state after non-terminal wake = %q, want watching", prRow.WatchState)
	}

	// Unwatch returns thread to inbox immediately.
	ur := unwatchTool.Execute(map[string]interface{}{"pr_id": prID})
	if ur.Error != "" {
		t.Fatalf("unwatch_pull_request error: %s", ur.Error)
	}
	code, gotTh = h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid, nil)
	if code != http.StatusOK || str(gotTh, "attention_state") != storepkg.AttentionInbox {
		t.Fatalf("GET thread after unwatch = %d %+v, want inbox", code, gotTh)
	}
}

func TestPRWakeEnqueuesOnRunningTurn(t *testing.T) {
	// First model call blocks so the thread has an active running turn; the
	// running turn's first reply invokes a fast read tool so consumeSteers runs
	// before the second model call and delivers the enqueued PR wake!
	stub := newStubModel(t, 1,
		scriptedReply{toolCalls: []agent.ToolCall{{ID: "tc1", Type: "function", Function: agent.ToolCallFunction{Name: "list-dir", Arguments: `{}`}}}},
		scriptedReply{content: "Handled PR wake inline."},
	)
	t.Cleanup(stub.unblock)

	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	var clkMu sync.Mutex
	curTime := time.Date(2026, 11, 21, 6, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return curTime }
	h.srv.prMonitorMu.Lock()
	h.srv.prCfgOverride = prMonitorConfig{pollInterval: 30 * time.Second, nowFn: nowFn}
	h.srv.prMonitorMu.Unlock()

	forge := &scriptedForge{
		cred: true,
		snap: scmspkg.PullSnapshot{
			Number: 18, WebURL: "https://git.example.com/acme/workbench/pulls/18",
			State: "open", Mergeable: boolPtrT(true), HeadSHA: "aaa111", CIState: "pending",
		},
	}
	h.srv.forge = forge

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "enqueue wake"})
	tid := str(th, "id")

	if _, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/18"); err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}

	// Start an active turn on the thread (blocks on stub call 1).
	if _, err := h.srv.startTurn(context.Background(), tid, "work on branch", "", "", nil); err != nil {
		t.Fatalf("startTurn: %v", err)
	}
	waitTurnCount(t, h.srv, tid, 1)

	// Trigger CI failure while that turn is running.
	forge.setSnapshot(scmspkg.PullSnapshot{
		Number: 18, WebURL: "https://git.example.com/acme/workbench/pulls/18",
		State: "open", Mergeable: boolPtrT(true), HeadSHA: "aaa111", CIState: "failure",
		Checks: []scmspkg.CheckStatus{{Context: "ci / test", Status: "failure", Description: "go test failed"}},
	}, nil)
	clkMu.Lock()
	curTime = curTime.Add(31 * time.Second)
	clkMu.Unlock()

	h.srv.pollDuePRsOnce(context.Background())

	wakes := h.srv.store.ListThreadPRWakes(tid)
	if len(wakes) != 1 || wakes[0].State != storepkg.PRWakeDispatched {
		t.Fatalf("expected 1 dispatched wake via enqueue, got %+v", wakes)
	}

	// Unblock the running turn so it finishes; the wake rides the FIFO into
	// a second turn instead of steering into the first.
	stub.unblock()
	turns := waitAllTurnsFinished(t, h.srv, tid, 2)
	if len(turns) != 2 {
		t.Fatalf("expected wake to ride FIFO into a second turn (2 turns total), got %d turns", len(turns))
	}
	foundWakeMsg := false
	for _, m := range h.srv.store.ListMessages(tid) {
		if m.Role == "user" && strings.Contains(m.Text, "[PR Monitor Wake]") && strings.Contains(m.Text, "ci / test: failure") {
			foundWakeMsg = true
			break
		}
	}
	if !foundWakeMsg {
		t.Fatalf("enqueued PR wake message not recorded in durable transcript: %+v", h.srv.store.ListMessages(tid))
	}
}

func TestPRCommentConflictCoalescingCooldownAndTerminalSettle(t *testing.T) {
	stub := newStubModel(t, 0,
		scriptedReply{content: "Reply 1"},
		scriptedReply{content: "Reply 2"},
		scriptedReply{content: "Reply 3"},
	)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	var clkMu sync.Mutex
	curTime := time.Date(2026, 11, 21, 7, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return curTime }
	advance := func(d time.Duration) { clkMu.Lock(); curTime = curTime.Add(d); clkMu.Unlock() }

	h.srv.prMonitorMu.Lock()
	h.srv.prCfgOverride = prMonitorConfig{
		pollInterval: 30 * time.Second,
		wakeCooldown: 60 * time.Second,
		nowFn:        nowFn,
	}
	h.srv.prMonitorMu.Unlock()

	forge := &scriptedForge{
		cred: true,
		snap: scmspkg.PullSnapshot{
			Number: 18, WebURL: "https://git.example.com/acme/workbench/pulls/18",
			State: "open", Mergeable: boolPtrT(true), HeadSHA: "aaa111", CIState: "success",
			MaxCommentID: 10, MaxReviewID: 2, CommentCount: 1,
		},
	}
	h.srv.forge = forge

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "coalesce + cooldown"})
	tid := str(th, "id")

	pr, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/18")
	if err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}

	// 1. Comment + review + conflict all land in one tick -> coalesced into ONE wake.
	forge.setSnapshot(scmspkg.PullSnapshot{
		Number: 18, WebURL: pr.WebURL,
		State: "open", Mergeable: boolPtrT(false), HeadSHA: "aaa111", CIState: "success",
		MaxCommentID: 11, MaxReviewID: 3, CommentCount: 3,
		Comments: []scmspkg.PullComment{
			{ID: 11, Author: "kit", Body: "please rebase", Kind: "comment"},
			{ID: 3, Author: "reviewer", Body: "needs changes", Kind: "review", State: "REQUEST_CHANGES"},
		},
	}, nil)
	advance(31 * time.Second)
	h.srv.pollDuePRsOnce(context.Background())
	waitAllTurnsFinished(t, h.srv, tid, 1)

	wakes := h.srv.store.ListThreadPRWakes(tid)
	if len(wakes) != 1 {
		t.Fatalf("expected 1 coalesced wake, got %d", len(wakes))
	}
	if !strings.Contains(wakes[0].TriggersJSON, "comment_added") || !strings.Contains(wakes[0].TriggersJSON, "conflict_detected") {
		t.Fatalf("coalesced triggers = %s, want comment_added + conflict_detected", wakes[0].TriggersJSON)
	}

	// 2. Within 60s cooldown (30s later), a new comment #12 arrives -> deferred (no 2nd wake yet).
	forge.setSnapshot(scmspkg.PullSnapshot{
		Number: 18, WebURL: pr.WebURL,
		State: "open", Mergeable: boolPtrT(false), HeadSHA: "aaa111", CIState: "success",
		MaxCommentID: 12, MaxReviewID: 3, CommentCount: 4,
		Comments: []scmspkg.PullComment{
			{ID: 12, Author: "kit", Body: "second comment inside cooldown", Kind: "comment"},
		},
	}, nil)
	advance(31 * time.Second)
	h.srv.pollDuePRsOnce(context.Background())
	if wakes := h.srv.store.ListThreadPRWakes(tid); len(wakes) != 1 {
		t.Fatalf("expected cooldown to defer 2nd wake, got %d wakes", len(wakes))
	}

	// 3. Past 60s cooldown, comment #12 flushes cleanly on the next due poll.
	advance(30 * time.Second)
	h.srv.pollDuePRsOnce(context.Background())
	waitAllTurnsFinished(t, h.srv, tid, 2)
	if wakes := h.srv.store.ListThreadPRWakes(tid); len(wakes) != 2 || !strings.Contains(wakes[1].Summary, "second comment inside cooldown") {
		t.Fatalf("deferred comment should flush after cooldown: %+v", wakes)
	}

	// 4. Immediately inside cooldown (only 31s later), PR merges -> terminal bypasses cooldown,
	// fires final wake, settles watch_state=settled, returns thread to inbox.
	forge.setSnapshot(scmspkg.PullSnapshot{
		Number: 18, WebURL: pr.WebURL,
		State: "closed", Merged: true, Mergeable: boolPtrT(true), HeadSHA: "aaa111", CIState: "success",
		MaxCommentID: 12, MaxReviewID: 3, CommentCount: 4,
	}, nil)
	advance(31 * time.Second)
	h.srv.pollDuePRsOnce(context.Background())
	waitAllTurnsFinished(t, h.srv, tid, 3)

	wakes = h.srv.store.ListThreadPRWakes(tid)
	if len(wakes) != 3 || !strings.Contains(wakes[2].TriggersJSON, "pr_merged") {
		t.Fatalf("terminal merge should bypass cooldown: %+v", wakes)
	}
	gotPR, _ := h.srv.store.GetThreadPullRequest(pr.ID)
	if gotPR.WatchState != storepkg.PRWatchSettled {
		t.Fatalf("watch_state after merge = %q, want settled", gotPR.WatchState)
	}
	if attn, n := h.srv.store.ThreadAttention(tid); attn != storepkg.AttentionInbox || n != 0 {
		t.Fatalf("attention after settle = (%q, %d), want (inbox, 0)", attn, n)
	}
}

func TestPRPollErrorsBackoffEscalationAndZeroSecretLeakage(t *testing.T) {
	const secretTok = "gitea-super-secret-xyz987"
	var failMode sync.Mutex
	shouldFail := false

	giteaSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failMode.Lock()
		failing := shouldFail
		failMode.Unlock()
		if failing {
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprintf(w, "upstream failure echoing %s", secretTok)
			return
		}
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/pulls/18"):
			fmt.Fprint(w, `{"number":18,"title":"Live test","state":"open","merged":false,"mergeable":true,"html_url":"`+r.Host+`","head":{"ref":"f","sha":"abc123"},"base":{"ref":"main"}}`)
		case strings.HasSuffix(r.URL.Path, "/status"):
			fmt.Fprint(w, `{"state":"pending","total_count":1,"statuses":[{"context":"ci","status":"pending"}]}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(giteaSrv.Close)

	h := newTestServerWith(t, nil)
	h.srv.forge = &scmspkg.Gitea{Token: secretTok, Client: giteaSrv.Client()}

	var clkMu sync.Mutex
	curTime := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return curTime }
	advance := func(d time.Duration) { clkMu.Lock(); curTime = curTime.Add(d); clkMu.Unlock() }

	h.srv.prMonitorMu.Lock()
	h.srv.prCfgOverride = prMonitorConfig{
		pollInterval:   30 * time.Second,
		maxBackoff:     5 * time.Minute,
		escalateErrors: 5,
		nowFn:          nowFn,
	}
	h.srv.prMonitorMu.Unlock()

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "backoff test"})
	tid := str(th, "id")

	prURL := giteaSrv.URL + "/kit/demo/pulls/18"
	pr, attn, _, err := h.srv.watchPullRequest(context.Background(), tid, prURL)
	if err != nil || attn != storepkg.AttentionWatching {
		t.Fatalf("watchPullRequest: attn=%q err=%v", attn, err)
	}

	// Flip Gitea to 502 echoing secretTok and verify exponential backoff + escalation at 5.
	failMode.Lock()
	shouldFail = true
	failMode.Unlock()

	expectedBackoffs := []time.Duration{
		30 * time.Second,
		60 * time.Second,
		2 * time.Minute,
		4 * time.Minute,
		5 * time.Minute, // capped at 5m
	}
	for i, wantBackoff := range expectedBackoffs {
		advance(10 * time.Minute)
		pollAt := nowFn()
		h.srv.pollDuePRsOnce(context.Background())

		cur, _ := h.srv.store.GetThreadPullRequest(pr.ID)
		if cur.ConsecutiveErrors != i+1 {
			t.Fatalf("iteration %d: consecutive_errors = %d, want %d", i+1, cur.ConsecutiveErrors, i+1)
		}
		if cur.LastPollError == nil || strings.Contains(*cur.LastPollError, secretTok) {
			t.Fatalf("iteration %d: last_poll_error missing or leaked secret: %v", i+1, cur.LastPollError)
		}
		nextAt, err := parseStoreTime(*cur.NextPollAt)
		if err != nil || nextAt.Sub(pollAt) != wantBackoff {
			t.Fatalf("iteration %d: backoff = %v, want %v", i+1, nextAt.Sub(pollAt), wantBackoff)
		}
		gotAttn, _ := h.srv.store.ThreadAttention(tid)
		if i < 4 && (cur.Escalated || gotAttn != storepkg.AttentionWatching) {
			t.Fatalf("iteration %d: escalated early (%v, %q)", i+1, cur.Escalated, gotAttn)
		}
		if i == 4 && (!cur.Escalated || gotAttn != storepkg.AttentionInbox) {
			t.Fatalf("iteration 5: expected escalation to inbox, got escalated=%v attn=%q", cur.Escalated, gotAttn)
		}
	}

	// Verify zero secret leakage across the entire durable events table.
	for _, ev := range h.srv.store.ListEvents() {
		if strings.Contains(string(ev.Payload), secretTok) {
			t.Fatalf("event %s leaked secret token: %s", ev.Kind, ev.Payload)
		}
	}

	// Forge recovers -> consecutive_errors & escalated reset, attention returns to watching.
	failMode.Lock()
	shouldFail = false
	failMode.Unlock()
	advance(10 * time.Minute)
	h.srv.pollDuePRsOnce(context.Background())

	cur, _ := h.srv.store.GetThreadPullRequest(pr.ID)
	if cur.ConsecutiveErrors != 0 || cur.Escalated || cur.LastPollError != nil {
		t.Fatalf("expected recovery to clear errors: %+v", cur)
	}
	if attn, _ := h.srv.store.ThreadAttention(tid); attn != storepkg.AttentionWatching {
		t.Fatalf("attention after recovery = %q, want watching", attn)
	}
}

func TestPRRestartRecoveryAndDedupe(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "Recovered wake handled."})
	dataDir := t.TempDir()
	repo := newCommittedRepo(t)

	cfg := Config{
		Addr:            "127.0.0.1:7777",
		DataDir:         dataDir,
		Models:          []string{"alpha"},
		DefaultModel:    "alpha",
		InferenceURL:    stub.base(),
		InferenceAPIKey: "test-key",
	}
	srv1, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer 1: %v", err)
	}
	forge := &scriptedForge{
		cred: true,
		snap: scmspkg.PullSnapshot{
			Number: 18, WebURL: "https://git.example.com/acme/workbench/pulls/18",
			State: "open", Mergeable: boolPtrT(true), HeadSHA: "aaa111", CIState: "pending",
		},
	}
	srv1.forge = forge

	proj, err := srv1.store.CreateProject(storepkg.Project{Path: repo, IsGitRepo: true, DefaultModel: "alpha"})
	if err != nil {
		t.Fatalf("createProject: %v", err)
	}
	th, err := srv1.createThread(context.Background(), proj.ID, createThreadRequest{Title: "restart test"})
	if err != nil {
		t.Fatalf("createThread: %v", err)
	}
	pr, _, _, err := srv1.watchPullRequest(context.Background(), th.ID, "https://git.example.com/acme/workbench/pulls/18")
	if err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}

	// Simulate crash between cursor commit and wake dispatch by writing a
	// pending wake directly via CommitPullPollSuccess, then closing srv1.
	snapDone := scmspkg.PullSnapshot{
		Number: 18, WebURL: pr.WebURL,
		State: "open", Mergeable: boolPtrT(true), HeadSHA: "aaa111", CIState: "success",
	}
	triggers, _, dedupeKey, summary := diffPullSnapshot(pr, snapDone)
	tb, _ := json.Marshal(triggers)
	_, wRow, created, committed, err := srv1.store.CommitPullPollSuccess(
		pr.ID, snapshotToPatch(snapDone), storepkg.PRWatchWatching,
		time.Now().UTC().Format(time.RFC3339Nano),
		time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano),
		&storepkg.PRWake{
			PRLinkID: pr.ID, ThreadID: th.ID, DedupeKey: dedupeKey,
			TriggersJSON: string(tb), Summary: summary,
		},
	)
	if err != nil || !created || !committed || wRow == nil {
		t.Fatalf("seed pending wake: created=%v committed=%v err=%v", created, committed, err)
	}
	if err := srv1.Close(); err != nil {
		t.Fatalf("srv1.Close: %v", err)
	}

	// Reopen server on the same DataDir: startup recovery dispatches the
	// pending wake and resumes watching without double-firing the same frontier.
	srv2, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer 2: %v", err)
	}
	t.Cleanup(func() { _ = srv2.Close() })
	forge.setSnapshot(snapDone, nil)
	srv2.forge = forge

	turns := waitAllTurnsFinished(t, srv2, th.ID, 1)
	if len(turns) != 1 {
		t.Fatalf("expected 1 recovered wake turn, got %d", len(turns))
	}
	wakes := srv2.store.ListThreadPRWakes(th.ID)
	if len(wakes) != 1 || wakes[0].State != storepkg.PRWakeDispatched {
		t.Fatalf("recovered wake = %+v, want 1 dispatched", wakes)
	}

	// Polling the same snapshot after restart must NOT create a second wake.
	srv2.pollDuePRsOnce(context.Background())
	if wakes2 := srv2.store.ListThreadPRWakes(th.ID); len(wakes2) != 1 {
		t.Fatalf("expected no duplicate wake after restart poll, got %d", len(wakes2))
	}
}

func TestPRPolicyTierFreeAndWokenTurnEnforcesApprovalQueue(t *testing.T) {
	// 1. All 5 P12 tools classify as tierFree in every policy mode.
	for _, mode := range []string{modeUnmanaged, modeStandard, modeManaged} {
		for _, tool := range []string{
			linkPullRequestToolName,
			unlinkPullRequestToolName,
			listThreadPullRequestsToolName,
			watchPullRequestToolName,
			unwatchPullRequestToolName,
		} {
			tier, _, _ := classify(mode, tool, map[string]any{"url": "https://git.example.com/a/b/pulls/1"}, "/tmp/ws")
			if tier != tierFree {
				t.Fatalf("classify(%q, %q) = %q, want %q", mode, tool, tier, tierFree)
			}
		}
	}

	// 2. Woken turn on a `standard` thread attempting a `held` tool (`write`)
	// pauses on the thread's durable approval queue instead of escalating.
	stub := newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{
			ID:       "tc_write",
			Type:     "function",
			Function: agent.ToolCallFunction{Name: "write", Arguments: `{"path":"fix.txt","content":"fixed after CI failure"}`},
		}}},
		scriptedReply{content: "Applied fix after operator approval."},
	)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})

	var clkMu sync.Mutex
	curTime := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return curTime }
	h.srv.prMonitorMu.Lock()
	h.srv.prCfgOverride = prMonitorConfig{pollInterval: 30 * time.Second, nowFn: nowFn}
	h.srv.prMonitorMu.Unlock()

	forge := &scriptedForge{
		cred: true,
		snap: scmspkg.PullSnapshot{
			Number: 18, WebURL: "https://git.example.com/acme/workbench/pulls/18",
			State: "open", Mergeable: boolPtrT(true), HeadSHA: "aaa111", CIState: "pending",
		},
	}
	h.srv.forge = forge

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "policy wake"})
	tid := str(th, "id")
	// Standard mode is the default; confirm explicitly.
	if str(th, "access_mode") != modeStandard {
		t.Fatalf("expected default access_mode=standard, got %q", str(th, "access_mode"))
	}

	if _, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/18"); err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}

	forge.setSnapshot(scmspkg.PullSnapshot{
		Number: 18, WebURL: "https://git.example.com/acme/workbench/pulls/18",
		State: "open", Mergeable: boolPtrT(true), HeadSHA: "aaa111", CIState: "failure",
		Checks: []scmspkg.CheckStatus{{Context: "ci / lint", Status: "failure"}},
	}, nil)
	clkMu.Lock()
	curTime = curTime.Add(31 * time.Second)
	clkMu.Unlock()
	h.srv.pollDuePRsOnce(context.Background())

	// The woken turn must pause on the approval queue for `write`.
	rec := waitChildPendingDecision(t, h, tid)
	if rec.Tool != "write" || rec.Status != statusPending {
		t.Fatalf("expected pending write decision on woken turn, got %+v", rec)
	}
	if code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+rec.ID+"/decision", map[string]any{"verdict": "approve"}); code != http.StatusOK {
		t.Fatalf("approve decision: %d %v", code, body)
	}
	turns := waitAllTurnsFinished(t, h.srv, tid, 1)
	if turns[0].AccessMode != modeStandard || turns[0].State != "finished" {
		t.Fatalf("woken turn = %+v, want standard + finished", turns[0])
	}
}

func TestPRWatchCapsEnforced(t *testing.T) {
	if defaultPRMaxWatchesPerThread != 10 || defaultPRMaxWatchesServer != 50 {
		t.Fatalf("ratified D42 §7.4 caps changed: thread=%d server=%d", defaultPRMaxWatchesPerThread, defaultPRMaxWatchesServer)
	}
	h := newTestServerWith(t, nil)
	h.srv.forge = &scriptedForge{
		cred: true,
		snap: scmspkg.PullSnapshot{State: "open", Mergeable: boolPtrT(true), HeadSHA: "abc"},
	}
	h.srv.prMonitorMu.Lock()
	h.srv.prCfgOverride = prMonitorConfig{
		maxWatchesPerThread: 2,
		maxWatchesServer:    3,
	}
	h.srv.prMonitorMu.Unlock()

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	t1 := str(h.createThread(str(proj, "id"), map[string]any{"title": "t1"}), "id")
	t2 := str(h.createThread(str(proj, "id"), map[string]any{"title": "t2"}), "id")

	// Thread cap = 2.
	for _, n := range []int{1, 2} {
		url := fmt.Sprintf("https://git.example.com/acme/workbench/pulls/%d", n)
		if _, _, _, err := h.srv.watchPullRequest(context.Background(), t1, url); err != nil {
			t.Fatalf("watch #%d on t1: %v", n, err)
		}
	}
	if _, _, _, err := h.srv.watchPullRequest(context.Background(), t1, "https://git.example.com/acme/workbench/pulls/3"); err == nil || !strings.Contains(err.Error(), "cap 2") {
		t.Fatalf("expected thread cap error, got %v", err)
	}

	// Server cap = 3 (t1 has 2, t2 adds 1 -> 3rd succeeds, 4th fails).
	if _, _, _, err := h.srv.watchPullRequest(context.Background(), t2, "https://git.example.com/acme/workbench/pulls/4"); err != nil {
		t.Fatalf("watch #4 on t2: %v", err)
	}
	if _, _, _, err := h.srv.watchPullRequest(context.Background(), t2, "https://git.example.com/acme/workbench/pulls/5"); err == nil || !strings.Contains(err.Error(), "cap 3") {
		t.Fatalf("expected server cap error, got %v", err)
	}
}

func TestPRWatchAlreadyMergedAndWSReplay(t *testing.T) {
	h := newTestServerWith(t, nil)
	h.srv.forge = &scriptedForge{
		cred: true,
		snap: scmspkg.PullSnapshot{
			Number: 17,
			WebURL: "https://git.example.com/acme/workbench/pulls/17",
			Title:  "Already merged",
			State:  "closed",
			Merged: true,
		},
	}

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	tid := str(h.createThread(str(proj, "id"), map[string]any{"title": "settled + replay"}), "id")

	pr, attn, count, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/17")
	if err != nil {
		t.Fatalf("watchPullRequest on merged PR: %v", err)
	}
	if pr.WatchState != storepkg.PRWatchSettled || attn != storepkg.AttentionInbox || count != 0 {
		t.Fatalf("merged PR watch = (state=%q, attn=%q, count=%d), want (settled, inbox, 0)", pr.WatchState, attn, count)
	}

	// Verify O16 reconnect replay ring captured pr.linked and pr.watch_state with monotonic seqs.
	_, frames, _, subID, _ := h.srv.events.connect(tid, 0)
	defer h.srv.events.unsubscribe(tid, subID)
	seen := map[string]bool{}
	var lastSeq int64
	for _, f := range frames {
		if f.Seq <= lastSeq {
			t.Fatalf("non-monotonic seq %d after %d", f.Seq, lastSeq)
		}
		lastSeq = f.Seq
		seen[f.Kind] = true
	}
	if !seen["pr.linked"] || !seen["pr.watch_state"] {
		t.Fatalf("replay ring missing PR events: %+v", seen)
	}
}

func TestPRAction(t *testing.T) {
	const secretTok = "tok-pr-action"
	var (
		mu        sync.Mutex
		lastMerge string
		lastClose bool
	)
	giteaSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token "+secretTok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("content-type", "application/json")
		switch r.URL.Path {
		case "/api/v1/repos/kit/demo/pulls/18":
			if r.Method == http.MethodGet {
				fmt.Fprint(w, `{"number":18,"title":"action test","state":"open","merged":false,"mergeable":true,"html_url":"https://git.example.com/kit/demo/pulls/18","head":{"ref":"f","sha":"aaa"},"base":{"ref":"main"}}`)
				return
			}
			if r.Method == http.MethodPatch {
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["state"] == "closed" {
					mu.Lock()
					lastClose = true
					mu.Unlock()
					w.WriteHeader(http.StatusOK)
					return
				}
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "/api/v1/repos/kit/demo/pulls/18/merge":
			if r.Method == http.MethodPost {
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				lastMerge = body["Do"]
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "/api/v1/repos/kit/demo/pulls/18/reviews":
			if r.Method == http.MethodGet {
				fmt.Fprint(w, `[]`)
				return
			}
			if r.Method == http.MethodPost {
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["event"] == "APPROVED" || body["event"] == "REQUEST_CHANGES" {
					w.WriteHeader(http.StatusCreated)
					return
				}
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "/api/v1/repos/kit/demo/commits/aaa/status":
			fmt.Fprint(w, `{"state":"success","total_count":1,"statuses":[{"context":"ci","status":"success"}]}`)
		case "/api/v1/repos/kit/demo/issues/18/comments":
			fmt.Fprint(w, `[]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(giteaSrv.Close)

	h := newTestServerWith(t, nil)
	h.srv.forge = &scmspkg.Gitea{Token: secretTok, Client: giteaSrv.Client()}

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "action test"})
	tid := str(th, "id")

	// Link the PR first.
	linkTool := &linkPullRequestTool{server: h.srv, threadID: tid}
	r := linkTool.Execute(map[string]interface{}{"url": "https://git.example.com/kit/demo/pulls/18"})
	if r.Error != "" {
		t.Fatalf("link error: %s", r.Error)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(r.Output), &out)
	prID := out["pr_id"].(string)

	// Test merge action.
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/pulls/"+prID+"/action", map[string]any{
		"action":       "merge",
		"merge_method": "squash",
	})
	if code != http.StatusOK {
		t.Fatalf("merge action: %d %v", code, body)
	}
	mu.Lock()
	if lastMerge != "squash" {
		t.Fatalf("merge method not passed: %q", lastMerge)
	}
	mu.Unlock()

	// Test close action.
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/pulls/"+prID+"/action", map[string]any{
		"action": "close",
	})
	if code != http.StatusOK {
		t.Fatalf("close action: %d %v", code, body)
	}
	mu.Lock()
	if !lastClose {
		t.Fatalf("close not invoked")
	}
	mu.Unlock()

	// Test approve action.
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/pulls/"+prID+"/action", map[string]any{
		"action": "approve",
		"body":   "looks good",
	})
	if code != http.StatusOK {
		t.Fatalf("approve action: %d %v", code, body)
	}

	// Test request_changes action.
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/pulls/"+prID+"/action", map[string]any{
		"action": "request_changes",
		"body":   "needs work",
	})
	if code != http.StatusOK {
		t.Fatalf("request_changes action: %d %v", code, body)
	}

	// Test invalid action -> 400.
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/pulls/"+prID+"/action", map[string]any{
		"action": "invalid_action",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid action should be 400, got %d %v", code, body)
	}
}

// --- Regression: terminal actions must persist the merged/closed state ------
//
// actOnThreadPullRequest used to throw the terminal snapshot patch away and
// call StopWatchingPullRequest only, leaving merged=false/pr_state=open in
// SQLite: the PR chip flipped back to "Watch" and looked open until a fresh
// poll rediscovered merged=true.

// actorForge extends scriptedForge with PullActor write actions.
type actorForge struct {
	*scriptedForge
	mu     sync.Mutex
	acted  []scmspkg.PullActionRequest
	failAt string // when set, ActOnPullRequest fails on this action
}

func (f *actorForge) ActOnPullRequest(ctx context.Context, repoURL string, number int, req scmspkg.PullActionRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failAt != "" && req.Action == f.failAt {
		return fmt.Errorf("boom %s", req.Action)
	}
	f.acted = append(f.acted, req)
	return nil
}

func (f *actorForge) actionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.acted)
}

func prActionResponse(t *testing.T, h *testServer, tid, prID string, req map[string]any) storepkg.ThreadPullRequest {
	t.Helper()
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/pulls/"+prID+"/action", req)
	if code != http.StatusOK {
		t.Fatalf("action %v: %d %v", req["action"], code, body)
	}
	pull, ok := body["pull"].(map[string]any)
	if !ok {
		t.Fatalf("action response missing pull: %v", body)
	}
	raw, err := json.Marshal(pull)
	if err != nil {
		t.Fatalf("marshal pull: %v", err)
	}
	var pr storepkg.ThreadPullRequest
	if err := json.Unmarshal(raw, &pr); err != nil {
		t.Fatalf("unmarshal pull: %v", err)
	}
	return pr
}

func prRow(t *testing.T, h *testServer, prID string) storepkg.ThreadPullRequest {
	t.Helper()
	row, ok := h.srv.store.GetThreadPullRequest(prID)
	if !ok {
		t.Fatalf("PR row %s missing", prID)
	}
	return row
}

func lastWatchStateEvent(t *testing.T, h *testServer, tid string) map[string]any {
	t.Helper()
	_, frames, _, subID, _ := h.srv.events.connect(tid, 0)
	h.srv.events.unsubscribe(tid, subID)
	var last map[string]any
	for _, f := range frames {
		if f.Kind == "pr.watch_state" {
			pl := map[string]any{}
			if err := json.Unmarshal(f.Payload, &pl); err != nil {
				t.Fatalf("unmarshal pr.watch_state payload: %v", err)
			}
			last = pl
		}
	}
	if last == nil {
		t.Fatal("no pr.watch_state event in replay ring")
	}
	return last
}

func TestPRActionMergeSettlesImmediately(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot scmspkg.PullSnapshot
		snapErr  error
	}{
		{"snapshot reflects merged", scmspkg.PullSnapshot{
			Number: 21, WebURL: "https://git.example.com/acme/workbench/pulls/21",
			State: "closed", Merged: true, HeadSHA: "aaa",
		}, nil},
		{"snapshot lags still open", scmspkg.PullSnapshot{
			Number: 21, WebURL: "https://git.example.com/acme/workbench/pulls/21",
			State: "open", Mergeable: boolPtrT(true), HeadSHA: "aaa",
		}, nil},
		{"snapshot errors", scmspkg.PullSnapshot{}, fmt.Errorf("read-after-write lag")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestServerWith(t, nil)
			af := &actorForge{scriptedForge: &scriptedForge{cred: true}}
			// Baseline: open while linking/watching; the post-action snapshot
			// then reflects tc.snapshot / tc.snapErr (merge lag or error).
			af.scriptedForge.setSnapshot(scmspkg.PullSnapshot{
				Number: 21, WebURL: "https://git.example.com/acme/workbench/pulls/21",
				State: "open", Mergeable: boolPtrT(true), HeadSHA: "aaa",
			}, nil)
			h.srv.forge = af

			repo := newCommittedRepo(t)
			proj := h.openProject(repo, nil)
			tid := str(h.createThread(str(proj, "id"), map[string]any{"title": "merge settle"}), "id")

			pr, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/21")
			if err != nil {
				t.Fatalf("watchPullRequest: %v", err)
			}
			if pr.WatchState != storepkg.PRWatchWatching {
				t.Fatalf("baseline watch_state = %q, want watching", pr.WatchState)
			}

			// Flip to the post-action snapshot only now, simulating the
			// read-after-write state the merge produced.
			af.scriptedForge.setSnapshot(tc.snapshot, tc.snapErr)

			got := prActionResponse(t, h, tid, pr.ID, map[string]any{"action": "merge", "merge_method": "squash"})
			if !got.Merged || got.PRState != "closed" || got.WatchState != storepkg.PRWatchSettled {
				t.Fatalf("action response = (merged=%v, pr_state=%q, watch_state=%q), want (true, closed, settled)", got.Merged, got.PRState, got.WatchState)
			}

			row := prRow(t, h, pr.ID)
			if !row.Merged || row.PRState != "closed" || row.WatchState != storepkg.PRWatchSettled {
				t.Fatalf("persisted row = (merged=%v, pr_state=%q, watch_state=%q), want (true, closed, settled)", row.Merged, row.PRState, row.WatchState)
			}
			if row.NextPollAt != nil {
				t.Fatalf("settled row still has next_poll_at %q", *row.NextPollAt)
			}

			// The WebSocket event fires immediately, before any poll.
			ev := lastWatchStateEvent(t, h, tid)
			if ev["watch_state"] != storepkg.PRWatchSettled || ev["merged"] != true || ev["pr_state"] != "closed" {
				t.Fatalf("pr.watch_state event = %v, want settled+merged+closed", ev)
			}
		})
	}
}

func TestPRActionCloseSettlesImmediately(t *testing.T) {
	h := newTestServerWith(t, nil)
	h.srv.forge = &actorForge{scriptedForge: &scriptedForge{cred: true}}
	h.srv.forge.(*actorForge).scriptedForge.setSnapshot(scmspkg.PullSnapshot{
		Number: 22, WebURL: "https://git.example.com/acme/workbench/pulls/22",
		State: "open", Mergeable: boolPtrT(true), HeadSHA: "bbb",
	}, nil)

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	tid := str(h.createThread(str(proj, "id"), map[string]any{"title": "close settle"}), "id")

	pr, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/22")
	if err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}

	got := prActionResponse(t, h, tid, pr.ID, map[string]any{"action": "close"})
	if got.Merged {
		t.Fatalf("close must not mark merged, got %v", got.Merged)
	}
	if got.PRState != "closed" || got.WatchState != storepkg.PRWatchSettled {
		t.Fatalf("action response = (pr_state=%q, watch_state=%q), want (closed, settled)", got.PRState, got.WatchState)
	}
	row := prRow(t, h, pr.ID)
	if row.PRState != "closed" || row.WatchState != storepkg.PRWatchSettled {
		t.Fatalf("persisted row = (pr_state=%q, watch_state=%q), want (closed, settled)", row.PRState, row.WatchState)
	}
}

func TestPRActionApproveKeepsUnwatchedState(t *testing.T) {
	h := newTestServerWith(t, nil)
	af := &actorForge{scriptedForge: &scriptedForge{cred: true}}
	af.scriptedForge.setSnapshot(scmspkg.PullSnapshot{
		Number: 23, WebURL: "https://git.example.com/acme/workbench/pulls/23",
		State: "open", Mergeable: boolPtrT(true), HeadSHA: "ccc",
	}, nil)
	h.srv.forge = af

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	tid := str(h.createThread(str(proj, "id"), map[string]any{"title": "approve unwatched"}), "id")

	pr, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/23")
	if err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}
	if _, uerr := h.srv.store.StopWatchingPullRequest(pr.ID, h.srv.prNowRFC3339()); uerr != nil {
		t.Fatalf("unwatch: %v", uerr)
	}

	got := prActionResponse(t, h, tid, pr.ID, map[string]any{"action": "approve", "body": "lgtm"})
	if got.WatchState != storepkg.PRWatchUnwatched {
		t.Fatalf("approve on unwatched PR: watch_state = %q, want unwatched", got.WatchState)
	}
	row := prRow(t, h, pr.ID)
	if row.WatchState != storepkg.PRWatchUnwatched {
		t.Fatalf("persisted watch_state after approve = %q, want unwatched", row.WatchState)
	}
	if af.actionCount() != 1 {
		t.Fatalf("expected 1 action forwarded, got %d", af.actionCount())
	}
}

// --- Regression: UI merge/close must still wake the agent thread -----------
//
// PR #217 made Merge/Close in the PR Approve Bar settle the watch
// immediately (watching -> settled + merged/closed persisted + pr.watch_state
// broadcast). Because the poller only polls watching PRs, the [PR Monitor
// Wake] (pr_merged / pr_closed) the thread used to receive within seconds when
// the operator merged in Gitea never fired. The settle transaction now records
// the wake and actOnThreadPullRequest dispatches it asynchronously.

func waitForActionWake(t *testing.T, h *testServer, tid string) storepkg.PRWake {
	t.Helper()
	for i := 0; i < 200; i++ {
		wakes := h.srv.store.ListThreadPRWakes(tid)
		if len(wakes) == 1 && wakes[0].State != storepkg.PRWakePending {
			return wakes[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for a dispatched wake on %s", tid)
	return storepkg.PRWake{}
}

func TestPRActionMergeOnWatchedPRDispatchesWake(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "Saw the merge wake."})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	af := &actorForge{scriptedForge: &scriptedForge{cred: true}}
	af.scriptedForge.setSnapshot(scmspkg.PullSnapshot{
		Number: 31, WebURL: "https://git.example.com/acme/workbench/pulls/31",
		State: "open", Mergeable: boolPtrT(true), HeadSHA: "aaa",
	}, nil)
	h.srv.forge = af

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	tid := str(h.createThread(str(proj, "id"), map[string]any{"title": "merge wake"}), "id")

	pr, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/31")
	if err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}
	if pr.WatchState != storepkg.PRWatchWatching {
		t.Fatalf("baseline watch_state = %q, want watching", pr.WatchState)
	}

	got := prActionResponse(t, h, tid, pr.ID, map[string]any{"action": "merge", "merge_method": "squash"})
	if !got.Merged || got.PRState != "closed" || got.WatchState != storepkg.PRWatchSettled {
		t.Fatalf("action response = (merged=%v, pr_state=%q, watch_state=%q), want (true, closed, settled)", got.Merged, got.PRState, got.WatchState)
	}
	// PR #217 persistence stays intact even with the wake recorded.
	row := prRow(t, h, pr.ID)
	if !row.Merged || row.PRState != "closed" || row.WatchState != storepkg.PRWatchSettled {
		t.Fatalf("persisted row = (merged=%v, pr_state=%q, watch_state=%q), want (true, closed, settled)", row.Merged, row.PRState, row.WatchState)
	}

	// The terminal wake is recorded and delivered asynchronously.
	wake := waitForActionWake(t, h, tid)
	if all := h.srv.store.ListThreadPRWakes(tid); len(all) != 1 {
		t.Fatalf("expected exactly 1 wake, got %d", len(all))
	}
	if !strings.Contains(wake.TriggersJSON, "pr_merged") {
		t.Fatalf("wake triggers = %s, want pr_merged", wake.TriggersJSON)
	}
	if wake.State != storepkg.PRWakeDispatched {
		t.Fatalf("wake state = %q, want dispatched", wake.State)
	}
	// The wake prompt reached the thread as a user message.
	waitAllTurnsFinished(t, h.srv, tid, 1)
	msgs := h.srv.store.ListMessages(tid)
	found := false
	for _, m := range msgs {
		if m.Role == "user" && strings.Contains(m.Text, "[PR Monitor Wake]") && strings.Contains(m.Text, "pr_merged") {
			found = true
		}
	}
	if !found {
		t.Fatal("thread never received the [PR Monitor Wake] user message")
	}
}

func TestPRActionCloseOnWatchedPRDispatchesWake(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "Saw the close wake."})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	af := &actorForge{scriptedForge: &scriptedForge{cred: true}}
	af.scriptedForge.setSnapshot(scmspkg.PullSnapshot{
		Number: 32, WebURL: "https://git.example.com/acme/workbench/pulls/32",
		State: "open", Mergeable: boolPtrT(true), HeadSHA: "bbb",
	}, nil)
	h.srv.forge = af

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	tid := str(h.createThread(str(proj, "id"), map[string]any{"title": "close wake"}), "id")

	pr, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/32")
	if err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}

	got := prActionResponse(t, h, tid, pr.ID, map[string]any{"action": "close"})
	if got.Merged || got.PRState != "closed" || got.WatchState != storepkg.PRWatchSettled {
		t.Fatalf("action response = (merged=%v, pr_state=%q, watch_state=%q), want (false, closed, settled)", got.Merged, got.PRState, got.WatchState)
	}
	row := prRow(t, h, pr.ID)
	if row.PRState != "closed" || row.WatchState != storepkg.PRWatchSettled {
		t.Fatalf("persisted row = (pr_state=%q, watch_state=%q), want (closed, settled)", row.PRState, row.WatchState)
	}

	wake := waitForActionWake(t, h, tid)
	if len(h.srv.store.ListThreadPRWakes(tid)) != 1 {
		t.Fatalf("expected exactly 1 wake, got %d", len(h.srv.store.ListThreadPRWakes(tid)))
	}
	if !strings.Contains(wake.TriggersJSON, "pr_closed") || strings.Contains(wake.TriggersJSON, "pr_merged") {
		t.Fatalf("wake triggers = %s, want pr_closed only", wake.TriggersJSON)
	}
	waitAllTurnsFinished(t, h.srv, tid, 1)
	msgs := h.srv.store.ListMessages(tid)
	found := false
	for _, m := range msgs {
		if m.Role == "user" && strings.Contains(m.Text, "[PR Monitor Wake]") && strings.Contains(m.Text, "pr_closed") {
			found = true
		}
	}
	if !found {
		t.Fatal("thread never received the [PR Monitor Wake] user message")
	}
}

func TestPRActionMergeOnUnwatchedPRDispatchesNoWake(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "idle"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	af := &actorForge{scriptedForge: &scriptedForge{cred: true}}
	af.scriptedForge.setSnapshot(scmspkg.PullSnapshot{
		Number: 33, WebURL: "https://git.example.com/acme/workbench/pulls/33",
		State: "open", Mergeable: boolPtrT(true), HeadSHA: "ccc",
	}, nil)
	h.srv.forge = af

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	tid := str(h.createThread(str(proj, "id"), map[string]any{"title": "merge unwatched no wake"}), "id")

	pr, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/33")
	if err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}
	if _, uerr := h.srv.store.StopWatchingPullRequest(pr.ID, h.srv.prNowRFC3339()); uerr != nil {
		t.Fatalf("unwatch: %v", uerr)
	}

	got := prActionResponse(t, h, tid, pr.ID, map[string]any{"action": "merge", "merge_method": "squash"})
	// Terminal persistence still happens on an unwatched PR (PR #217).
	if !got.Merged || got.PRState != "closed" {
		t.Fatalf("action response = (merged=%v, pr_state=%q), want (true, closed)", got.Merged, got.PRState)
	}
	if got.WatchState != storepkg.PRWatchUnwatched {
		t.Fatalf("action response watch_state = %q, want unwatched (never resurrect a dropped watch)", got.WatchState)
	}
	row := prRow(t, h, pr.ID)
	if !row.Merged || row.PRState != "closed" || row.WatchState != storepkg.PRWatchUnwatched {
		t.Fatalf("persisted row = (merged=%v, pr_state=%q, watch_state=%q), want (true, closed, unwatched)", row.Merged, row.PRState, row.WatchState)
	}

	// No wake is recorded or dispatched for an unwatched PR. Give any
	// (erroneous) async dispatch a chance to land, then assert silence.
	time.Sleep(150 * time.Millisecond)
	if wakes := h.srv.store.ListThreadPRWakes(tid); len(wakes) != 0 {
		t.Fatalf("unwatched PR merge must not dispatch a wake, got %+v", wakes)
	}
	if turns := h.srv.store.ListTurns(tid); len(turns) != 0 {
		t.Fatalf("unwatched PR merge must not start a turn, got %d turns", len(turns))
	}
}

func TestPRActionApproveOnWatchedPRDispatchesNoTerminalWake(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "idle"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	af := &actorForge{scriptedForge: &scriptedForge{cred: true}}
	af.scriptedForge.setSnapshot(scmspkg.PullSnapshot{
		Number: 34, WebURL: "https://git.example.com/acme/workbench/pulls/34",
		State: "open", Mergeable: boolPtrT(true), HeadSHA: "ddd",
	}, nil)
	h.srv.forge = af

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	tid := str(h.createThread(str(proj, "id"), map[string]any{"title": "approve no wake"}), "id")

	pr, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/34")
	if err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}

	got := prActionResponse(t, h, tid, pr.ID, map[string]any{"action": "approve", "body": "lgtm"})
	if got.WatchState != storepkg.PRWatchWatching {
		t.Fatalf("approve on watching PR: watch_state = %q, want watching", got.WatchState)
	}
	row := prRow(t, h, pr.ID)
	if row.WatchState != storepkg.PRWatchWatching {
		t.Fatalf("persisted watch_state after approve = %q, want watching", row.WatchState)
	}

	time.Sleep(150 * time.Millisecond)
	if wakes := h.srv.store.ListThreadPRWakes(tid); len(wakes) != 0 {
		t.Fatalf("non-terminal action must not record a terminal wake, got %+v", wakes)
	}
	if turns := h.srv.store.ListTurns(tid); len(turns) != 0 {
		t.Fatalf("non-terminal action must not start a turn, got %d turns", len(turns))
	}
}

// TestPRWakeDispatchDuringShutdownIsSuppressed pins the lifecycle fix: a UI
// merge dispatches its terminal wake asynchronously (dispatchPRWakeAsync), so
// Close racing that goroutine must never let it touch a closed DB — the
// shutdown-suppressed dispatch leaves the wake pending (recoverPendingPRWakes
// retries it after a restart) and the drain (drainPRWakeDispatches) waits for
// its final store write before store.Close. swarm2 reproduced the pre-fix
// panic 5/5 under -race: startTurn -> resolveEndpointForThread -> ListEndpoints
// on a closed DB.
func TestPRWakeDispatchDuringShutdownIsSuppressed(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "Saw the merge wake."})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	af := &actorForge{scriptedForge: &scriptedForge{cred: true}}
	af.scriptedForge.setSnapshot(scmspkg.PullSnapshot{
		Number: 35, WebURL: "https://git.example.com/acme/workbench/pulls/35",
		State: "open", Mergeable: boolPtrT(true), HeadSHA: "eee",
	}, nil)
	h.srv.forge = af

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	tid := str(h.createThread(str(proj, "id"), map[string]any{"title": "shutdown wake"}), "id")

	pr, _, _, err := h.srv.watchPullRequest(context.Background(), tid, "https://git.example.com/acme/workbench/pulls/35")
	if err != nil {
		t.Fatalf("watchPullRequest: %v", err)
	}

	got := prActionResponse(t, h, tid, pr.ID, map[string]any{"action": "merge", "merge_method": "squash"})
	if !got.Merged || got.WatchState != storepkg.PRWatchSettled {
		t.Fatalf("action response = (merged=%v, watch_state=%q), want (true, settled)", got.Merged, got.WatchState)
	}

	// Close must drain the wake goroutine before closing the store. The
	// dispatch may be mid-flight (wake recorded, goroutine spawned, possibly
	// mid-startTurn); either way the DB must stay open until it finishes.
	// The t.Cleanup from newTestServerWith calls srv.Close() again (idempotent).
	if err := h.srv.Close(); err != nil {
		t.Fatalf("srv.Close() with an in-flight PR wake: %v", err)
	}
}
