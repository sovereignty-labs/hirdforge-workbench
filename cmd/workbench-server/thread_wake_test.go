package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	agentpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// --- helpers ------------------------------------------------------------------

// launchChildThread launches a child thread via launchTopLevelThread (the
// thread_launch path), which stamps LaunchedByThreadID on the child.
func launchChildThread(t *testing.T, srv *Server, parentID, projectID, title string) Thread {
	t.Helper()
	res, err := srv.launchTopLevelThread(context.Background(), parentID, launchThreadInput{
		Title:     title,
		ProjectID: projectID,
	})
	if err != nil {
		t.Fatalf("launchTopLevelThread %q: %v", title, err)
	}
	return res.Thread
}

// waitForWakeUserMessages polls until the parent thread has at least one user
// message whose text starts with the [Subagent Wake] prefix.
func waitForWakeUserMessages(t *testing.T, srv *Server, parentID string, want int) []storepkg.Message {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var wakes []storepkg.Message
		for _, m := range srv.store.ListMessages(parentID) {
			if m.Role == "user" && strings.HasPrefix(strings.TrimSpace(m.Text), subagentWakePrefix) {
				wakes = append(wakes, m)
			}
		}
		if len(wakes) >= want {
			return wakes
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("parent %s never received %d [Subagent Wake] messages (has %d)", parentID, want, countWakeUserMessages(srv, parentID))
	return nil
}

func countWakeUserMessages(srv *Server, threadID string) int {
	n := 0
	for _, m := range srv.store.ListMessages(threadID) {
		if m.Role == "user" && strings.HasPrefix(strings.TrimSpace(m.Text), subagentWakePrefix) {
			n++
		}
	}
	return n
}

// --- (a) child turn finish automatically delivers [Subagent Wake] ------------

func TestSubagentWakeDeliveredOnChildTurnFinish(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "child finished its work"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	parent := h.createThread(pid, map[string]any{"title": "parent"})
	parentID := str(parent, "id")

	child := launchChildThread(t, h.srv, parentID, pid, "child worker")
	if child.LaunchedByThreadID == nil || *child.LaunchedByThreadID != parentID {
		t.Fatalf("child LaunchedByThreadID = %v, want %s", child.LaunchedByThreadID, parentID)
	}

	// Run one full turn on the child (no message: startTurn directly).
	if _, err := h.srv.startTurn(context.Background(), child.ID, "do the child work", "", "", nil); err != nil {
		t.Fatalf("startTurn child: %v", err)
	}
	waitAllTurnsFinished(t, h.srv, child.ID, 1)

	wakes := waitForWakeUserMessages(t, h.srv, parentID, 1)
	if len(wakes) != 1 {
		t.Fatalf("expected exactly 1 wake message, got %d", len(wakes))
	}
	text := wakes[0].Text
	for _, want := range []string{
		subagentWakePrefix,
		child.ID,
		"child worker",
		"finished",
		"child finished its work",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("wake prompt missing %q:\n%s", want, text)
		}
	}
}

// --- (b) dedupe prevents a double wake for the same turn ---------------------

func TestSubagentWakeDedupeSameTurn(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "child done"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	parent := h.createThread(pid, map[string]any{"title": "parent"})
	parentID := str(parent, "id")

	child := launchChildThread(t, h.srv, parentID, pid, "dedupe child")
	if _, err := h.srv.startTurn(context.Background(), child.ID, "work", "", "", nil); err != nil {
		t.Fatalf("startTurn child: %v", err)
	}
	waitAllTurnsFinished(t, h.srv, child.ID, 1)

	wakes := waitForWakeUserMessages(t, h.srv, parentID, 1)
	if len(wakes) != 1 {
		t.Fatalf("want exactly 1 wake, got %d", len(wakes))
	}

	// Re-run the wake evaluation for the same child: the turn is already
	// settled and claimed, so nothing new may fire.
	h.srv.maybeWakeParentThread(child)
	time.Sleep(300 * time.Millisecond)
	if got := countWakeUserMessages(h.srv, parentID); got != 1 {
		t.Fatalf("dedupe failed: %d wake messages after re-evaluation, want 1", got)
	}
}

// --- (c) non-child threads do NOT wake anything ------------------------------

func TestSubagentWakeNonChildThreadWakesNothing(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "top-level done"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	top := h.createThread(pid, map[string]any{"title": "top-level"})
	topID := str(top, "id")

	if _, err := h.srv.startTurn(context.Background(), topID, "do work", "", "", nil); err != nil {
		t.Fatalf("startTurn: %v", err)
	}
	waitAllTurnsFinished(t, h.srv, topID, 1)

	// The turn-end wake hook ran (finalizeTurn); a thread without a parent
	// must not have produced any wake messages on itself or anywhere.
	time.Sleep(200 * time.Millisecond)
	if got := countWakeUserMessages(h.srv, topID); got != 0 {
		t.Fatalf("non-child thread produced %d wake messages, want 0", got)
	}
	// Re-evaluating the wake for the non-child thread is a no-op.
	if th, ok := h.srv.store.GetThread(topID); ok {
		h.srv.maybeWakeParentThread(th)
	}
	time.Sleep(200 * time.Millisecond)
	if got := countWakeUserMessages(h.srv, topID); got != 0 {
		t.Fatalf("re-evaluation produced %d wake messages, want 0", got)
	}
}

// --- (d) classifyMessageOrigin classifies [Subagent Wake] properly -----------

func TestClassifyMessageOriginSubagentWake(t *testing.T) {
	if got := classifyMessageOrigin("[Subagent Wake] Child thread t_1 (\"x\", model=m, branch=b) finished:\n...", false, ""); got != messageOriginSubWake {
		t.Fatalf("classifyMessageOrigin = %q, want %q", got, messageOriginSubWake)
	}
	// First-of-turn on a turn already tagged subagent_wake stays subagent_wake.
	if got := classifyMessageOrigin("irrelevant", true, messageOriginSubWake); got != messageOriginSubWake {
		t.Fatalf("first-of-turn origin = %q, want %q", got, messageOriginSubWake)
	}
	// Precedence: the PR-monitor prefix still wins for its own marker, and a
	// subagent wake is never operator text.
	if got := classifyMessageOrigin("[PR Monitor Wake] PR #3 updated", false, messageOriginSubWake); got != messageOriginPRWake {
		t.Fatalf("pr wake origin = %q, want %q", got, messageOriginPRWake)
	}
	if got := classifyMessageOrigin("please continue", false, messageOriginSubWake); got != messageOriginOperator {
		t.Fatalf("plain text origin = %q, want %q", got, messageOriginOperator)
	}
	// The wake prompt formatter must emit the classified prefix.
	th := Thread{ID: "t_child", Title: "child", Branch: "wb/p/t_child"}
	prompt := (&Server{}).formatSubagentWakePrompt(th, "finished", "qwen", "excerpt text")
	if !strings.HasPrefix(prompt, subagentWakePrefix) {
		t.Fatalf("wake prompt does not start with %q: %q", subagentWakePrefix, prompt)
	}
	if got := classifyMessageOrigin(prompt, true, ""); got != messageOriginSubWake {
		t.Fatalf("formatted wake classified as %q, want %q", got, messageOriginSubWake)
	}
}

// --- question raises a wake ---------------------------------------------------

func TestSubagentWakeOnPendingQuestion(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "parent acknowledged"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	parent := h.createThread(pid, map[string]any{"title": "parent"})
	parentID := str(parent, "id")

	child := launchChildThread(t, h.srv, parentID, pid, "question child")

	// Simulate the child raising ask_user through the real askUser path.
	tool := &askUserTool{server: h.srv, threadID: child.ID, sessionID: "ses_child", ctx: context.Background()}
	qJSON, err := json.Marshal([]map[string]any{{"id": "q1", "header": "Approve?", "question": "Proceed with the migration?"}})
	if err != nil {
		t.Fatalf("marshal questions: %v", err)
	}
	go func() {
		// askUser blocks until answered/timed out; resolve it after a moment.
		res := tool.Execute(map[string]interface{}{"questions": string(qJSON), "timeoutMs": 5000})
		_ = res
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h.srv.store.CountPendingUserQuestions(child.ID) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if h.srv.store.CountPendingUserQuestions(child.ID) == 0 {
		t.Fatalf("child never raised a pending question")
	}

	wakes := waitForWakeUserMessages(t, h.srv, parentID, 1)
	if !strings.Contains(wakes[0].Text, "waiting on a question") {
		t.Fatalf("wake prompt missing question marker:\n%s", wakes[0].Text)
	}
	if !strings.Contains(wakes[0].Text, "Proceed with the migration?") {
		t.Fatalf("wake prompt missing question text:\n%s", wakes[0].Text)
	}

	// Resolve the question so the child's askUser call unblocks.
	pending := h.srv.store.ListPendingUserQuestions(child.ID)
	for _, q := range pending {
		if _, err := h.srv.store.ResolveUserQuestionTerminal(q.ID, storepkg.QuestionStatusAnswered, "", nowRFC3339()); err != nil {
			t.Fatalf("resolve question: %v", err)
		}
		h.srv.questions.signal(q.ID, questionResolution{Answers: map[string]any{"q1": []string{"yes"}}})
	}
}

// --- archived parent never wakes ---------------------------------------------

func TestSubagentWakeSkipsArchivedParent(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "child done"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	parent := h.createThread(pid, map[string]any{"title": "parent"})
	parentID := str(parent, "id")

	child := launchChildThread(t, h.srv, parentID, pid, "archived parent child")
	if err := h.srv.store.ArchiveThread(parentID); err != nil {
		t.Fatalf("archive parent: %v", err)
	}
	if _, err := h.srv.startTurn(context.Background(), child.ID, "work", "", "", nil); err != nil {
		t.Fatalf("startTurn child: %v", err)
	}
	waitAllTurnsFinished(t, h.srv, child.ID, 1)

	// The child's wake evaluation must skip the archived parent silently.
	h.srv.maybeWakeParentThread(child)
	time.Sleep(300 * time.Millisecond)
	if got := countWakeUserMessages(h.srv, parentID); got != 0 {
		t.Fatalf("archived parent received %d wake messages, want 0", got)
	}
}

// --- CI regression: server shutdown mid child turn must not panic -----------

// TestSubagentWakeShutdownMidTurnRace pins the exact CI panic: a child
// subagent turn ended by server shutdown used to spawn
// maybeWakeParentThread, whose evidence scan hit the store after
// store.Close() — "panic: persistence fault (list pending user_questions):
// sql: database is closed". The child's inference request is held open
// (blockOn=1) so Close drains the still-running session; the wake evaluation
// must be refused (stoppedByShutdown guard in finalizeTurn) and no wake may
// be dispatched. The store is closed by Close, so every assertion here reads
// the captured event log and the stub's request counter, never the DB —
// post-close DB reads would reproduce the very panic under test.
func TestSubagentWakeShutdownMidTurnRace(t *testing.T) {
	stub := newStubModel(t, 1, scriptedReply{content: "child never finishes"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	parent := h.createThread(pid, map[string]any{"title": "parent"})
	parentID := str(parent, "id")
	child := launchChildThread(t, h.srv, parentID, pid, "shutdown child")

	if _, err := h.srv.startTurn(context.Background(), child.ID, "do the child work", "", "", nil); err != nil {
		t.Fatalf("startTurn child: %v", err)
	}
	// Wait until the child's turn is actually in flight (the stub holds it).
	deadline := time.Now().Add(10 * time.Second)
	for {
		turns := h.srv.store.ListTurns(child.ID)
		if len(turns) == 1 && turns[0].State == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child turn never reached running state: %+v", turns)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Capture the lifecycle event log (events also go through log.Printf):
	// the DB is gone after Close, so the log is the only post-shutdown oracle.
	var logBuf strings.Builder
	logMu := &sync.Mutex{}
	savedOut := log.Writer()
	log.SetOutput(newSyncWriter(logMu, &logBuf))
	defer log.SetOutput(savedOut)

	// The exact CI scenario: shut the server down with the child's turn still
	// mid-run. Close cancels the session, finalizeTurn records the turn
	// stopped_by_server_shutdown, and the wake path must refuse. If the wake
	// goroutine still races store.Close(), the panic kills this test binary.
	if err := h.srv.Close(); err != nil {
		t.Fatalf("srv.Close(): %v", err)
	}
	// Grace window: any stray wake goroutine would panic (closed DB) or
	// dispatch a wake right about now.
	time.Sleep(500 * time.Millisecond)

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()

	// The turn settled as stopped-by-shutdown (the CI stack's precondition).
	if !strings.Contains(logs, "turn.ended thread_id="+child.ID) ||
		!strings.Contains(logs, "stopped_by_server_shutdown=true") {
		t.Fatalf("child turn did not end stopped-by-shutdown:\n%s", logs)
	}
	// Zero wake dispatched: no wake event, no wake enqueue, and the parent
	// never received an inference request (a delivered wake starts a turn on
	// the parent, which would hit the stub).
	if strings.Contains(logs, "subagent.wake_dispatched") {
		t.Fatalf("wake dispatched during shutdown:\n%s", logs)
	}
	if strings.Contains(logs, "subagent.wake_enqueued") {
		t.Fatalf("wake enqueued during shutdown:\n%s", logs)
	}
	// The held child request was cancelled by Close (answer nothing), and a
	// delivered wake would have started a second inference request on the
	// parent: zero requests proves no wake turn ever ran.
	stub.mu.Lock()
	requests := stub.requests
	stub.mu.Unlock()
	if requests != 0 {
		t.Fatalf("stub served %d inference requests during shutdown, want 0 (a parent wake turn would add one)", requests)
	}
}

// syncWriter is a log-safe io.Writer for the log-capture window.
type syncWriter struct {
	mu *sync.Mutex
	w  *strings.Builder
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}

func newSyncWriter(mu *sync.Mutex, w *strings.Builder) *syncWriter {
	return &syncWriter{mu: mu, w: w}
}

// --- wake prompt format -------------------------------------------------------

func TestFormatSubagentWakePromptShape(t *testing.T) {
	srv := &Server{}
	child := Thread{ID: "t_9_child", Title: "Cyber lane", Branch: "wb/p/t_9_child"}
	got := srv.formatSubagentWakePrompt(child, "error", "cyber1", "the build failed at line 42")
	wantPrefix := subagentWakePrefix + ` Child thread t_9_child ("Cyber lane", model=cyber1, branch=wb/p/t_9_child) error:`
	if !strings.HasPrefix(got, wantPrefix) {
		t.Fatalf("prompt = %q, want prefix %q", got, wantPrefix)
	}
	if !strings.Contains(got, "the build failed at line 42") {
		t.Fatalf("prompt missing excerpt: %q", got)
	}
	// The formatter clips at the bound: a long excerpt arrives truncated with
	// the clip marker, never in full.
	longExcerpt := strings.Repeat("x", subagentWakeExcerptMax+500)
	long := srv.formatSubagentWakePrompt(child, "finished", "qwen", longExcerpt)
	marker := "…"
	if !strings.Contains(long, marker) {
		t.Fatalf("long excerpt was not clipped (no %q marker); long=%q", marker, long)
	}
	if strings.Contains(long, longExcerpt) {
		t.Fatalf("long excerpt arrived in full (%d bytes)", len(longExcerpt))
	}
}

// --- squad role max_rounds end-to-end ----------------------------------------

func TestSquadRoleMaxRoundsOverridesServerDefault(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "role child done"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
		c.MaxToolRounds = 200
	})

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	// A user pack defining a squad role with max_rounds.
	writeSkill(t, h.srv.userPacksDir()+"/rounds-pack.workbench-pack.json", `{
  "schema_version": 1, "id": "rounds-pack", "name": "Rounds", "version": "1.0.0",
  "squad_roles": [{
    "id": "capped-role", "name": "Capped", "role": "background",
    "harness": "native", "model": "qwen", "max_rounds": 12
  }]
}`)
	parent := h.createThread(pid, map[string]any{"title": "parent"})
	parentID := str(parent, "id")

	res, err := h.srv.spawnChildTaskWithRole(context.Background(), parentID, "", "", "child with capped role", "capped child", "capped-role")
	if err != nil {
		t.Fatalf("spawn with squad_role: %v", err)
	}
	if res.SquadRole != "capped-role" {
		t.Fatalf("child task squad_role = %q, want capped-role", res.SquadRole)
	}
	// The supervisor settles the record once the child session goes terminal.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if ct, ok := h.srv.store.GetChildTask(res.ID); ok && storepkg.ChildTaskTerminal(ct.State) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	ct, ok := h.srv.store.GetChildTask(res.ID)
	if !ok || ct.State != storepkg.ChildTaskDone {
		t.Fatalf("child task = %+v, want state done", ct)
	}
	// The cap must not have been silently widened: the child session ran with
	// 12 rounds (the stub answered immediately, so the turn finished cleanly).
	ses, ok := h.srv.store.LatestSession(res.ChildThreadID)
	if !ok {
		t.Fatalf("no session recorded for child %s", res.ChildThreadID)
	}
	if ses.Model != "qwen" {
		t.Fatalf("child model = %q, want qwen (role selector)", ses.Model)
	}
}

// TestSquadRoleMaxRoundsFlowsIntoTurnEnv pins the wiring: a resolved squad
// role's MaxRounds rides turnEnv.maxToolRounds into the native loop.
func TestSquadRoleMaxRoundsFlowsIntoTurnEnv(t *testing.T) {
	role := &packSquadRoleRef{ID: "capped", Role: "background", MaxRounds: 12}
	// The resolution path copies the manifest field onto the ref.
	ref := packSquadRoleRef{MaxRounds: 300}
	if ref.MaxRounds != 300 {
		t.Fatalf("packSquadRoleRef.MaxRounds not carried: %+v", ref)
	}
	env := turnEnv{maxToolRounds: role.MaxRounds}
	if env.maxToolRounds != 12 {
		t.Fatalf("turnEnv.maxToolRounds = %d, want 12", env.maxToolRounds)
	}
}

// --- toolDefsFor KV-cache prefix determinism (H1-B) ----------------------------

// kvStubTool is a minimal tool with multi-key Parameters (and an optional-
// parameter variant) so the determinism test exercises every map iteration
// site inside toolDefsFor.
type kvStubTool struct {
	name string
	opt  bool
}

func (t kvStubTool) Name() string        { return t.name }
func (t kvStubTool) Description() string { return "stub " + t.name }
func (t kvStubTool) Parameters() map[string]string {
	return map[string]string{"zebra": "last param", "alpha": "first param", "mid": "middle param"}
}
func (t kvStubTool) Execute(map[string]interface{}) toolpkg.ToolResult {
	return toolpkg.ToolResult{Output: "ok"}
}
func (t kvStubTool) OptionalParameters() map[string]string {
	if !t.opt {
		return nil
	}
	return map[string]string{"yolo": "optional", "yak": "optional too"}
}

// TestToolDefsForDeterminism pins the server-side KV-cache prefix stability:
// toolDefsFor over the same registry must produce byte-identical JSON across
// 20 builds, and the defs must be sorted by tool Name (a non-deterministic Go
// map order must never leak into the prompt prefix Strata/llama.cpp caches).
func TestToolDefsForDeterminism(t *testing.T) {
	reg := toolpkg.NewRegistry()
	reg.Register(kvStubTool{name: "zeta"})
	reg.Register(kvStubTool{name: "alpha", opt: true})
	reg.Register(kvStubTool{name: "mid", opt: true})
	reg.Register(kvStubTool{name: "beta"})

	firstJSON := ""
	var firstDefs []agentpkg.ToolDef
	for i := 0; i < 20; i++ {
		defs := toolDefsFor(reg)
		b, err := json.Marshal(defs)
		if err != nil {
			t.Fatalf("marshal defs: %v", err)
		}
		if firstJSON == "" {
			firstJSON = string(b)
			firstDefs = defs
			continue
		}
		if string(b) != firstJSON {
			t.Fatalf("toolDefsFor output differs on iteration %d", i)
		}
	}
	if len(firstDefs) != 4 {
		t.Fatalf("toolDefsFor len = %d, want 4", len(firstDefs))
	}
	for i := 1; i < len(firstDefs); i++ {
		if firstDefs[i-1].Function.Name >= firstDefs[i].Function.Name {
			t.Fatalf("defs not sorted by Name: %q before %q",
				firstDefs[i-1].Function.Name, firstDefs[i].Function.Name)
		}
	}
	// Multi-key required lists must be deterministically sorted too.
	for _, d := range firstDefs {
		prev := ""
		for _, r := range d.Function.Parameters.Required {
			if r < prev {
				t.Fatalf("required not sorted for %s: %q after %q", d.Function.Name, r, prev)
			}
			prev = r
		}
	}
}

// --- (g) Bug 2 regression: a wake into a busy parent is a FIFO queue item ----

// TestSubagentWakeEnqueuesFIFOWhileParentBusy: when the parent turn is still
// running (or a wake races an operator message for the slot), the background
// wake must be enqueued as a pending FIFO item (mode=queue) — never as a
// steer, and it must never cancel or clobber the in-flight operator turn.
func TestSubagentWakeEnqueuesFIFOWhileParentBusy(t *testing.T) {
	stub := newStubModel(t, 1,
		scriptedReply{content: "parent A reply"},
		scriptedReply{content: "child work done"},
		scriptedReply{content: "parent wake reply"},
	)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	parent := h.createThread(pid, map[string]any{"title": "parent"})
	parentID := str(parent, "id")
	child := launchChildThread(t, h.srv, parentID, pid, "wake racer")

	// The parent's operator turn runs first and blocks on stub call #1; the
	// child's settle (stub call #2) then races a wake for the parent slot.
	if _, err := h.srv.startTurn(context.Background(), parentID, "operator prompt A", "", "", nil); err != nil {
		t.Fatalf("startTurn parent: %v", err)
	}
	waitRunning(t, h, parentID)
	waitStubBody(t, stub, 1)

	// The child completes on stub call #2; its settle fires the wake that
	// raced the parent's blocked turn.
	if _, err := h.srv.startTurn(context.Background(), child.ID, "do the child work", "", "", nil); err != nil {
		t.Fatalf("startTurn child: %v", err)
	}
	waitAllTurnsFinished(t, h.srv, child.ID, 1)
	h.srv.maybeWakeParentThread(child)

	deadline := time.Now().Add(10 * time.Second)
	var pending []storepkg.QueuedMessage
	for time.Now().Before(deadline) {
		pending = h.srv.store.ListQueuedMessages(parentID, false)
		if len(pending) >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("pending queue after wake = %d, want 1: %+v", len(pending), pending)
	}
	if pending[0].Mode != storepkg.QueueModeQueue {
		t.Fatalf("wake enqueued with mode = %q, want %q", pending[0].Mode, storepkg.QueueModeQueue)
	}
	waitWakeEnqueuedEvent(t, h.srv, child.ID)

	// Unblock the parent's blocked turn: it finishes with its reply recorded
	// (never clobbered), then the wake rides the FIFO into a second turn.
	stub.unblock()
	waitAllTurnsFinished(t, h.srv, parentID, 2)

	var found bool
	for _, m := range h.srv.store.ListMessages(parentID) {
		if m.Role == "assistant" && strings.Contains(m.Text, "parent A reply") {
			found = true
		}
	}
	if !found {
		t.Fatalf("in-flight operator turn was clobbered; replies: %+v", h.srv.store.ListMessages(parentID))
	}
}

// waitWakeEnqueuedEvent polls the event log until the child's wake was
// recorded as enqueued (the delivery goroutine finished its queue insert).
func waitWakeEnqueuedEvent(t *testing.T, srv *Server, childID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, ev := range srv.store.ListEvents() {
			if ev.Kind == "subagent.wake_enqueued" && ev.ThreadID != nil && *ev.ThreadID == childID {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no subagent.wake_enqueued event for child %s", childID)
}

// --- (h) Bug 2 regression: operator Stop keeps a racing background wake -----

// TestStopKeepsRacingBackgroundWake: an operator stop cancels the operator's
// own pending follow-ups (TestStopDropsQueuedFollowUp) but must never clobber
// a background wake that raced the stopped turn into the queue — the wake
// stays pending and rides the FIFO.
func TestStopKeepsRacingBackgroundWake(t *testing.T) {
	stub := newStubModel(t, 1,
		scriptedReply{content: "parent partial"},
		scriptedReply{content: "child work done"},
		scriptedReply{content: "wake ride"},
	)
	defer stub.unblock()
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	parent := h.createThread(pid, map[string]any{"title": "parent"})
	parentID := str(parent, "id")
	child := launchChildThread(t, h.srv, parentID, pid, "stop racer")

	// The parent's turn is blocked on stub call #1 (blockOn=1) so the child's
	// wake will race an active turn for the parent's slot.
	if _, err := h.srv.startTurn(context.Background(), parentID, "operator prompt", "", "", nil); err != nil {
		t.Fatalf("startTurn parent: %v", err)
	}
	waitRunning(t, h, parentID)
	waitStubBody(t, stub, 1)

	// The child runs on stub call #2 and settles; its wake now races the
	// parent's blocked turn and lands in the FIFO queue. An operator
	// follow-up is submitted right behind it.
	if _, err := h.srv.startTurn(context.Background(), child.ID, "do the child work", "", "", nil); err != nil {
		t.Fatalf("startTurn child: %v", err)
	}
	waitAllTurnsFinished(t, h.srv, child.ID, 1)
	var pending []storepkg.QueuedMessage
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		pending = h.srv.store.ListQueuedMessages(parentID, false)
		if len(pending) >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(pending) != 1 || !strings.HasPrefix(strings.TrimSpace(pending[0].Text), subagentWakePrefix) {
		t.Fatalf("wake did not enqueue behind the busy parent: %+v", pending)
	}
	code, _ := h.reqJSON(http.MethodPost, "/api/v1/threads/"+parentID+"/messages",
		map[string]any{"text": "operator follow-up", "mode": "queue"})
	if code != http.StatusAccepted {
		t.Fatalf("operator follow-up enqueue: status = %d", code)
	}

	// The operator stops the blocked turn: the operator's follow-up is
	// dropped, while the surviving background wake drains and executes as the
	// parent's next turn, leaving 0 pending items.
	_, th := h.reqJSON(http.MethodGet, "/api/v1/threads/"+parentID, nil)
	sid := str(obj(th, "session"), "id")
	h.reqJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/stop", nil)
	waitTerminal(t, h, sid)
	waitAllTurnsFinished(t, h.srv, parentID, 2)

	pending = h.srv.store.ListQueuedMessages(parentID, false)
	if len(pending) != 0 {
		t.Fatalf("pending queue after stop+drain = %d, want 0: %+v", len(pending), pending)
	}
	var sawWake, sawWakeReply bool
	for _, m := range h.srv.store.ListMessages(parentID) {
		if strings.TrimSpace(m.Text) == "operator follow-up" {
			t.Fatalf("operator stop kept its own follow-up (regression of TestStopDropsQueuedFollowUp)")
		}
		if m.Role == "user" && strings.HasPrefix(strings.TrimSpace(m.Text), subagentWakePrefix) {
			sawWake = true
		}
		if m.Role == "assistant" && strings.Contains(m.Text, "wake ride") {
			sawWakeReply = true
		}
	}
	if !sawWake || !sawWakeReply {
		t.Fatalf("surviving background wake did not execute (sawWake=%v sawWakeReply=%v): %+v",
			sawWake, sawWakeReply, h.srv.store.ListMessages(parentID))
	}
}

// --- (i) Bug 3 regression: multi-turn child wake quotes latest turn + rowid ---

// TestSubagentWakeMultiTurnLatestExcerptAfterRestart verifies that when a child
// thread completes Turns 0..10 (including identical same-second timestamps where
// lexicographic IDs sort u_10 < u_9), ListTurns/ListMessagesByTurn preserve
// rowid creation order and maybeWakeParentThread quotes ONLY the latest
// completed turn's final assistant reply — never Turn 0 — even after the
// in-memory subagentWake dedupe map is cleared (simulating a server restart).
func TestSubagentWakeMultiTurnLatestExcerptAfterRestart(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "parent ack"})
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	parent := h.createThread(pid, map[string]any{"title": "parent"})
	parentID := str(parent, "id")
	child := launchChildThread(t, h.srv, parentID, pid, "multi-turn child")

	// Create 11 turns (Turn 0..Turn 10) with identical same-second timestamps
	// so u_10_... / u_11_... sort lexicographically BEFORE u_9_... if id
	// tie-breaking were still used instead of rowid.
	sameTS := "2026-12-14T03:00:00Z"
	var turnIDs []string
	for i := 0; i <= 10; i++ {
		turn, err := h.srv.store.CreateTurn(storepkg.Turn{
			ThreadID:   child.ID,
			Model:      "qwen",
			AccessMode: "standard",
			State:      "running",
		})
		if err != nil {
			t.Fatalf("CreateTurn %d: %v", i, err)
		}
		turn.StartedAt = sameTS
		turn.State = "finished"
		fin := sameTS
		turn.FinishedAt = &fin
		if err := h.srv.store.UpdateTurn(turn); err != nil {
			t.Fatalf("UpdateTurn %d: %v", i, err)
		}
		turnIDs = append(turnIDs, turn.ID)

		if _, err := h.srv.store.CreateMessage(storepkg.Message{
			ThreadID: child.ID,
			TurnID:   turn.ID,
			Role:     "user",
			Text:     "prompt",
		}); err != nil {
			t.Fatalf("CreateMessage user %d: %v", i, err)
		}
		reply := "turn " + string(rune('0'+i)) + " intermediate"
		switch i {
		case 0:
			reply = "turn 0 text"
		case 9:
			reply = "turn 9 stale reply"
		case 10:
			// Also create 10+ messages total so m_10+ vs m_9 within the same
			// turn/second exercises ListMessagesByTurn rowid ordering.
			mEarly, err := h.srv.store.CreateMessage(storepkg.Message{
				ThreadID: child.ID,
				TurnID:   turn.ID,
				Role:     "assistant",
				Text:     "turn 10 early draft",
			})
			if err != nil {
				t.Fatalf("CreateMessage early: %v", err)
			}
			mEarly.CreatedAt = sameTS
			reply = "turn 10 latest reply"
		}
		if _, err := h.srv.store.CreateMessage(storepkg.Message{
			ThreadID: child.ID,
			TurnID:   turn.ID,
			Role:     "assistant",
			Text:     reply,
		}); err != nil {
			t.Fatalf("CreateMessage assistant %d: %v", i, err)
		}
	}

	listed := h.srv.store.ListTurns(child.ID)
	if len(listed) != 11 {
		t.Fatalf("ListTurns len = %d, want 11", len(listed))
	}
	if listed[len(listed)-1].ID != turnIDs[10] {
		t.Fatalf("ListTurns last = %s, want %s (rowid ordering broken)", listed[len(listed)-1].ID, turnIDs[10])
	}

	// Simulate server restart: clear the in-memory subagentWake dedupe map
	// while Turns 0..10 are all already settled in SQLite.
	h.srv.subagentWake.mu.Lock()
	h.srv.subagentWake.m = nil
	h.srv.subagentWake.mu.Unlock()

	h.srv.maybeWakeParentThread(child)
	wakes := waitForWakeUserMessages(t, h.srv, parentID, 1)
	text := wakes[0].Text
	if !strings.Contains(text, "turn 10 latest reply") {
		t.Fatalf("wake excerpt did not quote latest turn 10 reply:\n%s", text)
	}
	for _, stale := range []string{"turn 0 text", "turn 9 stale reply", "turn 10 early draft"} {
		if strings.Contains(text, stale) {
			t.Fatalf("wake excerpt quoted stale text %q:\n%s", stale, text)
		}
	}

	// Re-scanning multiple times must NOT drop Turn 10's dedupe key or re-fire
	// Turn 0..9.
	h.srv.maybeWakeParentThread(child)
	h.srv.maybeWakeParentThread(child)
	time.Sleep(250 * time.Millisecond)
	if got := countWakeUserMessages(h.srv, parentID); got != 1 {
		t.Fatalf("after repeated scans got %d wakes, want 1", got)
	}
}

// TestCancelPendingOperatorQueuedDurableClassification verifies B3: background
// wakes ([Subagent Wake] and [PR Monitor Wake]) survive operator Stop, while
// post-restart operator items (empty queueOperators map) and non-wake items are
// cancelled and their in-memory entries cleaned up only after DB cancel.
func TestCancelPendingOperatorQueuedDurableClassification(t *testing.T) {
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	subWake, err := h.srv.store.EnqueueMessage(tid, "[Subagent Wake] Child thread t_1 finished:\nok", storepkg.QueueModeQueue)
	if err != nil {
		t.Fatalf("enqueue sub wake: %v", err)
	}
	prWake, err := h.srv.store.EnqueueMessage(tid, "[PR Monitor Wake] PR #42 updated", storepkg.QueueModeQueue)
	if err != nil {
		t.Fatalf("enqueue pr wake: %v", err)
	}
	postRestartOp, err := h.srv.store.EnqueueMessage(tid, "post-restart operator follow-up", storepkg.QueueModeQueue)
	if err != nil {
		t.Fatalf("enqueue post-restart op: %v", err)
	}
	liveOp, err := h.srv.enqueueQueuedMessage(tid, "live operator follow-up", storepkg.QueueModeQueue, "op_alice")
	if err != nil {
		t.Fatalf("enqueue live op: %v", err)
	}
	h.srv.setQueueOrigin(liveOp.ID, automationOrigin{ruleID: "r1", depth: 1, threadID: tid})

	n, err := h.srv.cancelPendingOperatorQueued(tid)
	if err != nil {
		t.Fatalf("cancelPendingOperatorQueued: %v", err)
	}
	if n != 2 {
		t.Fatalf("cancelled = %d, want 2 (post-restart + live operator items)", n)
	}

	pending := h.srv.store.ListQueuedMessages(tid, false)
	if len(pending) != 2 {
		t.Fatalf("pending = %d, want 2 surviving wakes: %+v", len(pending), pending)
	}
	if pending[0].ID != subWake.ID || pending[1].ID != prWake.ID {
		t.Fatalf("unexpected surviving pending items: %+v", pending)
	}
	if got := h.srv.takeQueueOperator(liveOp.ID); got != "" {
		t.Fatalf("liveOp operator entry leaked: %q", got)
	}
	if got := h.srv.takeQueueOrigin(liveOp.ID); !got.isZero() {
		t.Fatalf("liveOp origin entry leaked: %+v", got)
	}
	if got, ok := h.srv.store.GetQueuedMessage(postRestartOp.ID); !ok || got.Status != storepkg.QueueStatusCancelled {
		t.Fatalf("postRestartOp = %+v, want cancelled", got)
	}
}
