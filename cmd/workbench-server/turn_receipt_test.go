package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

func TestTurnReceiptChecksStrictHonesty(t *testing.T) {
	// 1. Node test runner structured counts (# pass / # fail and ℹ pass / ℹ fail).
	cNode := summarizeTurnChecks([]recordedCheckToolCall{
		{
			callID:  "c2",
			tool:    "exec",
			command: "node --test math.test.js",
			ok:      true,
			output:  "TAP version 13\n# tests 3\n# pass 3\n# fail 0\n",
		},
	})
	if cNode.Status != "passed" || cNode.Summary != "3 tests passed" || cNode.PassedCount == nil || *cNode.PassedCount != 3 || cNode.ToolCallID != "c2" {
		t.Fatalf("node pass = %+v", cNode)
	}

	// 2. Vitest structured failure counts (complete summary line).
	cVitestFail := summarizeTurnChecks([]recordedCheckToolCall{
		{
			callID:  "c5",
			tool:    "exec",
			command: "npx vitest run",
			ok:      false,
			output:  " Test Files  1 failed (1)\n      Tests  2 failed | 7 passed (9)\n",
		},
	})
	if cVitestFail.Status != "failed" || cVitestFail.Summary != "2 tests failed" ||
		cVitestFail.FailedCount == nil || *cVitestFail.FailedCount != 2 ||
		cVitestFail.PassedCount == nil || *cVitestFail.PassedCount != 7 ||
		cVitestFail.ToolCallID != "c5" {
		t.Fatalf("vitest fail = %+v", cVitestFail)
	}

	// 3. Go test verbose output counts explicit --- PASS: lines when complete.
	cGoVerbose := summarizeTurnChecks([]recordedCheckToolCall{
		{
			callID:  "c3",
			tool:    "exec",
			command: "go test -v ./...",
			ok:      true,
			output:  "=== RUN   TestAdd\n--- PASS: TestAdd (0.00s)\n=== RUN   TestSub\n--- PASS: TestSub (0.00s)\nPASS\nok  \texample.com/math\t0.012s\n",
		},
	})
	if cGoVerbose.Status != "passed" || cGoVerbose.Summary != "2 tests passed" || cGoVerbose.PassedCount == nil || *cGoVerbose.PassedCount != 2 {
		t.Fatalf("go verbose = %+v", cGoVerbose)
	}

	// 4. Strict honesty: non-verbose `go test` only prints package `ok` lines;
	// NEVER fabricate a test count from package count!
	cGoQuiet := summarizeTurnChecks([]recordedCheckToolCall{
		{
			callID:  "c4",
			tool:    "exec",
			command: "go test ./...",
			ok:      true,
			output:  "ok  \texample.com/pkg1\t0.011s\nok  \texample.com/pkg2\t0.022s\n",
		},
	})
	if cGoQuiet.Status != "passed" || cGoQuiet.Summary != "Test command passed" || cGoQuiet.PassedCount != nil || cGoQuiet.FailedCount != nil {
		t.Fatalf("go quiet must not fabricate counts: %+v", cGoQuiet)
	}

	// 5. Failed check with no structured counts -> "Checks failed" with nil counts.
	cFailNoCount := summarizeTurnChecks([]recordedCheckToolCall{
		{
			callID:  "c7",
			tool:    "exec",
			command: "npm test",
			ok:      false,
			output:  "SyntaxError: Unexpected token '}'",
		},
	})
	if cFailNoCount.Status != "failed" || cFailNoCount.Summary != "Checks failed" || cFailNoCount.FailedCount != nil || cFailNoCount.ToolCallID != "c7" {
		t.Fatalf("unstructured fail = %+v", cFailNoCount)
	}

	// 6. Non-check commands do not fabricate check status.
	cNone := summarizeTurnChecks([]recordedCheckToolCall{
		{callID: "c1", tool: "exec", command: "git status", ok: true, output: "nothing to commit"},
		{callID: "c2", tool: "read", command: "", ok: true, output: "hello"},
	})
	if cNone.Status != "none" || cNone.Summary != "No checks recorded" {
		t.Fatalf("non-check calls = %+v", cNone)
	}

	// 7. B4 mixed outcomes: an earlier failed test MUST NOT be masked by a
	// later passing unrelated command (e.g. go vet).
	cMixed := summarizeTurnChecks([]recordedCheckToolCall{
		{
			callID:  "c10",
			tool:    "exec",
			command: "npx vitest run",
			ok:      false,
			output:  "      Tests  1 failed | 4 passed (5)\n",
		},
		{
			callID:  "c11",
			tool:    "exec",
			command: "go vet ./...",
			ok:      true,
			output:  "",
		},
	})
	if cMixed.Status != "failed" || cMixed.ToolCallID != "c10" || cMixed.FailedCount == nil || *cMixed.FailedCount != 1 {
		t.Fatalf("mixed outcomes must preserve unresolved failure: %+v", cMixed)
	}

	// 8. B4 retry of the SAME normalized command passing resolves its failure.
	cRetried := summarizeTurnChecks([]recordedCheckToolCall{
		{
			callID:  "c10",
			tool:    "exec",
			command: "npx   vitest   run",
			ok:      false,
			output:  "      Tests  1 failed | 4 passed (5)\n",
		},
		{
			callID:  "c12",
			tool:    "exec",
			command: "npx vitest run",
			ok:      true,
			output:  "      Tests  5 passed (5)\n",
		},
	})
	if cRetried.Status != "passed" || cRetried.Summary != "5 tests passed" || cRetried.ToolCallID != "c12" {
		t.Fatalf("retried same command should resolve failure: %+v", cRetried)
	}

	// 9. B4 truncated/incomplete summaries MUST NOT parse numeric counts.
	cPartialVitest := summarizeTurnChecks([]recordedCheckToolCall{
		{
			callID:  "c13",
			tool:    "exec",
			command: "npx vitest run",
			ok:      true,
			output:  "      Tests  5 passed", // missing "(5)" complete terminator
		},
	})
	if cPartialVitest.Status != "passed" || cPartialVitest.PassedCount != nil || cPartialVitest.Summary != "Test command passed" {
		t.Fatalf("incomplete vitest summary must not parse count: %+v", cPartialVitest)
	}
	cTruncGo := summarizeTurnChecks([]recordedCheckToolCall{
		{
			callID:          "c14",
			tool:            "exec",
			command:         "go test -v ./...",
			ok:              true,
			output:          "--- PASS: TestOnlyTail (0.00s)\nPASS\n",
			outputTruncated: true,
		},
	})
	if cTruncGo.Status != "passed" || cTruncGo.PassedCount != nil || cTruncGo.Summary != "Test command passed" {
		t.Fatalf("truncated go -v output must not report partial count: %+v", cTruncGo)
	}

	// 10. B4 contradictory exit status: exit 0 with parsed failures MUST be failed.
	cContradict := summarizeTurnChecks([]recordedCheckToolCall{
		{
			callID:  "c15",
			tool:    "exec",
			command: "npx vitest run",
			ok:      true, // process wrapper swallowed non-zero exit
			output:  "      Tests  2 failed | 3 passed (5)\n",
		},
	})
	if cContradict.Status != "failed" || cContradict.FailedCount == nil || *cContradict.FailedCount != 2 {
		t.Fatalf("contradictory exit 0 with failed tests must report failed: %+v", cContradict)
	}
}

func TestTurnReceiptB2B3BoundsNonRegularAndHonestSnapshotStates(t *testing.T) {
	repo := newCommittedRepo(t)
	ctx := context.Background()

	// B2: Cancelled context returns unavailable immediately.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	snapCancelled := captureWorktreeSnapshot(cancelledCtx, repo)
	if snapCancelled.state != snapshotUnavailable || !snapCancelled.incomplete {
		t.Fatalf("cancelled snapshot = %+v, want unavailable+incomplete", snapCancelled)
	}

	// B2: Non-regular untracked files (FIFO named pipe and symlink) are skipped
	// via os.Lstat without ever blocking on open!
	fifoPath := filepath.Join(repo, "untracked.fifo")
	hasFIFO := createTestFIFO(t, fifoPath)
	symPath := filepath.Join(repo, "untracked.link")
	if err := os.Symlink("/etc/hosts", symPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	regPath := filepath.Join(repo, "regular.txt")
	if err := os.WriteFile(regPath, []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatalf("write regular: %v", err)
	}
	snapNonReg := captureWorktreeSnapshot(ctx, repo)
	if !snapNonReg.isUsable() {
		t.Fatalf("snapshot with FIFO/symlink should remain usable: %+v", snapNonReg)
	}
	if snapNonReg.files["regular.txt"].additions != 3 {
		t.Errorf("regular.txt additions = %d, want 3", snapNonReg.files["regular.txt"].additions)
	}
	if hasFIFO && snapNonReg.files["untracked.fifo"].additions != 0 {
		t.Errorf("non-regular FIFO must have 0 line reads: fifo=%+v", snapNonReg.files["untracked.fifo"])
	}
	if snapNonReg.files["untracked.link"].additions != 0 {
		t.Errorf("non-regular symlink must have 0 line reads: link=%+v", snapNonReg.files["untracked.link"])
	}
	if hasFIFO {
		_ = os.Remove(fifoPath)
	}
	_ = os.Remove(symPath)

	// B2: Tight file/byte budget stops scanning early and marks snapshot incomplete.
	for i := 0; i < 6; i++ {
		_ = os.WriteFile(filepath.Join(repo, fmt.Sprintf("bulk_%d.txt", i)), []byte(strings.Repeat("x\n", 100)), 0o644)
	}
	snapBudget := captureWorktreeSnapshotWithBudget(ctx, repo, worktreeSnapshotBudget{
		maxStatFiles:           100,
		maxUntrackedFiles:      2,
		maxUntrackedTotalBytes: 256,
		maxPerFileBytes:        128,
	})
	if snapBudget.state != snapshotIncomplete || !snapBudget.incomplete {
		t.Fatalf("budget-capped snapshot = %+v, want snapshotIncomplete", snapBudget)
	}

	// B3: Unavailable before-snapshot MUST NOT diff against empty tree when after has HEAD.
	afterComplete := captureWorktreeSnapshot(ctx, repo)
	beforeUnavailable := worktreeSnapshot{state: snapshotUnavailable, incomplete: true}
	_, _, add, del, attr, incomplete := computeTurnReceiptFiles(ctx, repo, beforeUnavailable, afterComplete, false)
	if attr != "worktree_changes" || !incomplete || add != 0 || del != 0 {
		t.Fatalf("unavailable before snapshot must be conservative: attr=%q incomplete=%v add=%d del=%d", attr, incomplete, add, del)
	}

	// B3: Non-git directory (where git status fails) returns snapshotUnavailable.
	nonGitDir := t.TempDir()
	snapNonGit := captureWorktreeSnapshot(ctx, nonGitDir)
	if snapNonGit.state != snapshotUnavailable {
		t.Fatalf("non-git snapshot state = %q, want unavailable", snapNonGit.state)
	}
}

func TestTurnReceiptB7FailedToolPreservesTrailingDiagnostics(t *testing.T) {
	prefix := strings.Repeat("compiling module info line...\n", 80) // > 2000 bytes
	tail := "FAIL src/math.test.ts\nAssertionError: expected 5 to equal 4\nTests  1 failed | 2 passed (3)\n"
	fullOut := prefix + tail

	m := newSessionMapper(newEventBus(), Session{ID: "s_1", ThreadID: "t_1"}, time.Now(), nil, nil)
	teFail := m.toolEndPayload(agent.Event{
		Tool:   "exec",
		Result: toolpkg.ToolResult{Output: fullOut, Error: "exit status 1"},
	}, "c9", map[string]any{"command": "npx vitest run"}, time.Now())

	if teFail.OK {
		t.Fatalf("expected failed tool_end")
	}
	if !strings.Contains(teFail.ResultExcerpt, "AssertionError: expected 5 to equal 4") ||
		!strings.Contains(teFail.ResultExcerpt, "Tests  1 failed | 2 passed (3)") {
		t.Fatalf("failed ResultExcerpt dropped trailing diagnostics: %q", teFail.ResultExcerpt)
	}
	if !strings.Contains(teFail.Evidence.Summary, "AssertionError: expected 5 to equal 4") {
		t.Fatalf("failed Evidence.Summary dropped trailing diagnostics: %q", teFail.Evidence.Summary)
	}
	if len(teFail.ResultExcerpt) > failedExcerptLimit+16 {
		t.Fatalf("failed ResultExcerpt not bounded: len=%d", len(teFail.ResultExcerpt))
	}

	// Passing tool keeps standard head truncation.
	teOk := m.toolEndPayload(agent.Event{
		Tool:   "exec",
		Result: toolpkg.ToolResult{Output: fullOut, Error: ""},
	}, "c10", map[string]any{"command": "npx vitest run"}, time.Now())
	if !teOk.OK || len(teOk.ResultExcerpt) > excerptLimit+8 {
		t.Fatalf("ok ResultExcerpt should use standard excerptLimit: ok=%v len=%d", teOk.OK, len(teOk.ResultExcerpt))
	}
}

func TestTurnReceiptWorktreeSnapshotDeltaAttributionAndCap(t *testing.T) {
	repo := newCommittedRepo(t)
	ctx := context.Background()

	// Seed an existing tracked file and commit it.
	baseFile := filepath.Join(repo, "math.js")
	if err := os.WriteFile(baseFile, []byte("export const add = (a, b) => a + b;\n"), 0o644); err != nil {
		t.Fatalf("write math.js: %v", err)
	}
	gitRun(t, repo, "add", "math.js")
	gitRun(t, repo, "commit", "-m", "add math.js")

	// Clean before snapshot -> modify math.js + add untracked math.test.js.
	before := captureWorktreeSnapshot(ctx, repo)
	if before.state != snapshotComplete || before.head == "" {
		t.Fatalf("before snapshot invalid: %+v", before)
	}
	if err := os.WriteFile(baseFile, []byte("export const add = (a, b) => a + b;\nexport const sub = (a, b) => a - b;\n"), 0o644); err != nil {
		t.Fatalf("modify math.js: %v", err)
	}
	testFile := filepath.Join(repo, "math.test.js")
	if err := os.WriteFile(testFile, []byte("import assert from 'node:assert';\nassert.equal(1+1, 2);\n"), 0o644); err != nil {
		t.Fatalf("write math.test.js: %v", err)
	}

	after := captureWorktreeSnapshot(ctx, repo)
	files, total, add, del, attr, incomplete := computeTurnReceiptFiles(ctx, repo, before, after, false)
	if attr != "turn_delta" || incomplete {
		t.Errorf("attribution = %q incomplete=%v, want turn_delta/false", attr, incomplete)
	}
	if total != 2 || len(files) != 2 {
		t.Fatalf("files = %+v (total %d), want 2", files, total)
	}
	if add != 3 || del != 0 {
		t.Errorf("add=%d del=%d, want 3/0; files=%+v", add, del, files)
	}
	if after.revision == before.revision {
		t.Errorf("worktree revision did not advance after edits: %q", after.revision)
	}

	// Shared workspace -> attribution must be "worktree_changes".
	_, _, _, _, sharedAttr, _ := computeTurnReceiptFiles(ctx, repo, before, after, true)
	if sharedAttr != "worktree_changes" {
		t.Errorf("shared workspace attribution = %q, want worktree_changes", sharedAttr)
	}

	// Cap at 50 files while reporting exact total_files.
	capBefore := captureWorktreeSnapshot(ctx, repo)
	for i := 0; i < 60; i++ {
		p := filepath.Join(repo, fmt.Sprintf("gen_%02d.txt", i))
		if err := os.WriteFile(p, []byte("line\n"), 0o644); err != nil {
			t.Fatalf("write gen_%02d: %v", i, err)
		}
	}
	capAfter := captureWorktreeSnapshot(ctx, repo)
	capFiles, capTotal, _, _, _, _ := computeTurnReceiptFiles(ctx, repo, capBefore, capAfter, false)
	if len(capFiles) != turnReceiptMaxFiles || capTotal != 60 {
		t.Fatalf("capFiles=%d capTotal=%d, want %d/60", len(capFiles), capTotal, turnReceiptMaxFiles)
	}
}

type receiptTestHarness struct {
	id  string
	run func(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error)
}

func (h *receiptTestHarness) ID() string { return h.id }
func (h *receiptTestHarness) Probe(context.Context) (harness.Info, error) {
	return harness.Info{ID: h.id, Name: "ReceiptTest", Driver: "native", Status: harness.StatusReady}, nil
}
func (h *receiptTestHarness) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
	return h.run(ctx, spec, io)
}

func TestTurnReceiptEndToEndLiveAndReloadPersistence(t *testing.T) {
	repo := newCommittedRepo(t)
	srv, err := NewServer(Config{
		DataDir:         t.TempDir(),
		InferenceURL:    "http://127.0.0.1:4000/v1",
		InferenceAPIKey: "test-key",
		Models:          []string{"qwen4-35b"},
		DefaultModel:    "qwen4-35b",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	// Register an in-process scripted native harness and clear external harnesses
	// so the full runSession -> captureWorktreeSnapshot -> TurnIO -> eventBus ->
	// persistTurnAside -> messagesView pipeline runs deterministically in-process.
	srv.harnesses = map[string]harness.Harness{
		harness.NativeID: &receiptTestHarness{
			id: harness.NativeID,
			run: func(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
				if err := os.WriteFile(
					filepath.Join(spec.Workdir, "math.js"),
					[]byte("export const add = (a, b) => a + b;\nexport const mul = (a, b) => a * b;\n"),
					0o644,
				); err != nil {
					return harness.TurnResult{}, err
				}
				io.ToolStart(harness.ToolStart{CallID: "c1", Tool: "write", ArgsExcerpt: `{"path":"math.js"}`})
				io.ToolEnd(harness.ToolEnd{CallID: "c1", Tool: "write", OK: true, Path: "math.js", DurationMS: 12})

				io.ToolStart(harness.ToolStart{CallID: "c2", Tool: "exec", ArgsExcerpt: `{"command":"node --test math.test.js"}`})
				io.ToolEnd(harness.ToolEnd{
					CallID:        "c2",
					Tool:          "exec",
					OK:            true,
					Command:       "node --test math.test.js",
					ResultExcerpt: "TAP version 13\n# tests 2\n# pass 2\n# fail 0\n",
					Summary:       "2 tests passed",
					DurationMS:    45,
				})
				io.Text("Implemented math.js and verified tests pass.")
				return harness.TurnResult{Final: "Implemented math.js and verified tests pass."}, nil
			},
		},
	}

	doJSON := func(method, path string, body any) (int, []byte) {
		var rdr *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}

	code, projRaw := doJSON(http.MethodPost, "/api/v1/projects", map[string]any{"path": repo})
	if code != http.StatusCreated {
		t.Fatalf("create project status = %d: %s", code, string(projRaw))
	}
	var proj Project
	_ = json.Unmarshal(projRaw, &proj)

	code, thRaw := doJSON(http.MethodPost, "/api/v1/projects/"+proj.ID+"/threads", map[string]any{
		"title":      "receipt-e2e",
		"harness_id": harness.NativeID,
	})
	if code != http.StatusCreated {
		t.Fatalf("create thread status = %d: %s", code, string(thRaw))
	}
	var th Thread
	_ = json.Unmarshal(thRaw, &th)

	// Subscribe to the live thread event bus before starting the turn.
	_, _, _, subID, ch := srv.events.connect(th.ID, 0)
	defer srv.events.unsubscribe(th.ID, subID)

	code, msgResp := doJSON(http.MethodPost, "/api/v1/threads/"+th.ID+"/messages", map[string]any{
		"text": "Create math.js and run tests",
	})
	if code != http.StatusAccepted {
		t.Fatalf("post message status = %d: %s", code, string(msgResp))
	}

	var liveReceipt *storepkg.TurnReceipt
	deadline := time.After(15 * time.Second)
	for {
		select {
		case env := <-ch:
			if env.Kind == "done" {
				var p payloadDone
				if err := json.Unmarshal(env.Payload, &p); err == nil && p.Receipt != nil {
					liveReceipt = p.Receipt
				}
			} else if env.Kind == "turn_receipt" {
				var r storepkg.TurnReceipt
				if err := json.Unmarshal(env.Payload, &r); err == nil {
					liveReceipt = &r
				}
			}
			if env.Kind == "session_stopped" {
				goto doneStream
			}
		case <-deadline:
			t.Fatal("timed out waiting for session_stopped")
		}
	}
doneStream:
	if liveReceipt == nil {
		t.Fatalf("live stream missing TurnReceipt")
	}
	if liveReceipt.TotalFiles != 1 || len(liveReceipt.Files) != 1 || liveReceipt.Files[0].Path != "math.js" {
		t.Fatalf("live receipt files = %+v", liveReceipt.Files)
	}
	if liveReceipt.TotalAdditions != 2 {
		t.Errorf("live receipt additions = %d, want 2", liveReceipt.TotalAdditions)
	}
	if liveReceipt.Checks.Status != "passed" || liveReceipt.Checks.Summary != "2 tests passed" ||
		liveReceipt.Checks.PassedCount == nil || *liveReceipt.Checks.PassedCount != 2 {
		t.Errorf("live receipt checks = %+v, want passed (2 tests passed)", liveReceipt.Checks)
	}
	if liveReceipt.Model != "qwen4-35b" {
		t.Errorf("live receipt model = %q, want qwen4-35b", liveReceipt.Model)
	}
	if liveReceipt.WorktreeHead == "" {
		t.Errorf("live receipt worktree_head is empty")
	}

	// Reload: GET /api/v1/threads/{id}/messages must return the exact persisted receipt.
	code, raw := doJSON(http.MethodGet, "/api/v1/threads/"+th.ID+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("get messages status = %d", code)
	}
	var msgs messagesResponse
	if err := json.Unmarshal(raw, &msgs); err != nil {
		t.Fatalf("unmarshal messages: %v", err)
	}
	if len(msgs.Turns) != 1 || msgs.Turns[0].Receipt == nil {
		t.Fatalf("reloaded turns missing receipt: %+v", msgs.Turns)
	}
	reloaded := msgs.Turns[0].Receipt
	if reloaded.TotalFiles != liveReceipt.TotalFiles ||
		reloaded.TotalAdditions != liveReceipt.TotalAdditions ||
		reloaded.Checks.Status != liveReceipt.Checks.Status ||
		reloaded.Checks.Summary != liveReceipt.Checks.Summary ||
		reloaded.WorktreeHead != liveReceipt.WorktreeHead {
		t.Fatalf("reloaded receipt %+v != live receipt %+v", reloaded, liveReceipt)
	}
	if msgs.WorktreeHead != reloaded.WorktreeHead {
		t.Errorf("current worktree_head %q != receipt %q before any post-turn edits", msgs.WorktreeHead, reloaded.WorktreeHead)
	}

	// Mutate the worktree after the turn: reloaded messagesResponse.WorktreeHead
	// must diverge so the UI marks "Worktree updated since receipt".
	if err := os.WriteFile(filepath.Join(th.WorktreePath, "after.txt"), []byte("changed later\n"), 0o644); err != nil {
		t.Fatalf("write after.txt: %v", err)
	}
	_, raw2 := doJSON(http.MethodGet, "/api/v1/threads/"+th.ID+"/messages", nil)
	var msgs2 messagesResponse
	if err := json.Unmarshal(raw2, &msgs2); err != nil {
		t.Fatalf("unmarshal messages2: %v", err)
	}
	if msgs2.WorktreeHead == "" || msgs2.WorktreeHead == reloaded.WorktreeHead {
		t.Errorf("expected current worktree_head (%q) to differ from receipt (%q) after post-turn edit", msgs2.WorktreeHead, reloaded.WorktreeHead)
	}
}

func TestTurnReceiptB2AggregateReadBudgetStrictlyBounded(t *testing.T) {
	dir := t.TempDir()
	// Three files of 60 bytes each = 180 bytes total; budget is 100 bytes, per-file 50 bytes.
	payload := bytes.Repeat([]byte("a\n"), 30) // 60 bytes
	paths := []string{
		filepath.Join(dir, "f1.txt"),
		filepath.Join(dir, "f2.txt"),
		filepath.Join(dir, "f3.txt"),
	}
	for _, p := range paths {
		if err := os.WriteFile(p, payload, 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	const maxBudget = 100
	const perFile = 50
	remaining := maxBudget
	totalRead := 0
	anyCap := false
	for _, p := range paths {
		if remaining <= 0 {
			anyCap = true
			break
		}
		_, readBytes, opened, hitCap := countUntrackedLinesBounded(context.Background(), p, perFile, remaining)
		if opened {
			totalRead += readBytes
			remaining -= readBytes
		}
		if hitCap {
			anyCap = true
		}
	}
	if totalRead > maxBudget {
		t.Fatalf("B2 violation: totalRead = %d exceeded maxBudget = %d", totalRead, maxBudget)
	}
	if !anyCap {
		t.Fatalf("expected hitCap=true when files exceed budget")
	}

	// Also verify exact boundary: remainingBudget == perFileMax (no +1 probe overread!).
	_, readBytes, opened, hitCap := countUntrackedLinesBounded(context.Background(), paths[0], 50, 50)
	if !opened || readBytes > 50 || !hitCap {
		t.Fatalf("boundary call: opened=%v readBytes=%d hitCap=%v; want opened=true readBytes<=50 hitCap=true", opened, readBytes, hitCap)
	}
}

func TestTurnReceiptB3UntrackedStatAndOpenErrorsMarkIncomplete(t *testing.T) {
	dir := t.TempDir()
	// 1. Missing file (stat error) must return hitCap=true (incomplete), never pretending 0 additions.
	lines, readBytes, opened, hitCap := countUntrackedLinesBounded(
		context.Background(),
		filepath.Join(dir, "does-not-exist.txt"),
		1024,
		4096,
	)
	if lines != 0 || readBytes != 0 || opened || !hitCap {
		t.Fatalf("stat error: got lines=%d readBytes=%d opened=%v hitCap=%v; want hitCap=true", lines, readBytes, opened, hitCap)
	}

	// 2. Unreadable untracked file (open error) in a real repo marks snapshot incomplete
	// and forces conservative "worktree_changes" attribution.
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0000 file mode open errors")
	}
	repo := newCommittedRepo(t)
	before := captureWorktreeSnapshot(context.Background(), repo)
	secret := filepath.Join(repo, "unreadable.txt")
	if err := os.WriteFile(secret, []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatalf("write unreadable: %v", err)
	}
	if err := os.Chmod(secret, 0o000); err != nil {
		t.Fatalf("chmod 0000: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(secret, 0o644) })

	after := captureWorktreeSnapshot(context.Background(), repo)
	if !after.incomplete || after.state != snapshotIncomplete {
		t.Fatalf("expected incomplete snapshot on unreadable untracked file, got state=%v incomplete=%v", after.state, after.incomplete)
	}
	_, _, totalAdd, totalDel, attr, incomplete := computeTurnReceiptFiles(context.Background(), repo, before, after, false)
	if !incomplete || attr != "worktree_changes" {
		t.Fatalf("expected incomplete=true attribution=worktree_changes, got incomplete=%v attr=%q", incomplete, attr)
	}
	if totalAdd != 0 || totalDel != 0 {
		t.Fatalf("expected omitted/zero totals when incomplete, got +%d -%d", totalAdd, totalDel)
	}
}

func TestTurnReceiptB4NativeExec30KiBElisionMarkerBlocksPartialCounts(t *testing.T) {
	// Exact headTailElide marker emitted by pkg/tools/exec.go at 30 KiB.
	elidedGoVerbose := strings.Join([]string{
		"=== RUN   TestAlpha",
		"--- PASS: TestAlpha (0.00s)",
		"",
		"...[truncated 18432 bytes — head+tail kept; full output saved to /tmp/workbench-exec-123.log — read or grep it instead of re-running]...",
		"",
		"=== RUN   TestOmega",
		"--- PASS: TestOmega (0.00s)",
		"PASS",
		"ok  \texample.com/pkg\t0.42s",
		"[exit:0 | 0.4s | 49152 bytes]",
	}, "\n")

	if !hasExecTruncationMarker(elidedGoVerbose) {
		t.Fatalf("hasExecTruncationMarker failed to detect pkg/tools/exec.go elision marker")
	}

	// Direct parseStructuredTestCounts with outputTruncated=false must still detect the marker
	// and refuse to report partial count "2 tests passed".
	if p, f, ok := parseStructuredTestCounts(elidedGoVerbose, false); ok || p != 0 || f != 0 {
		t.Fatalf("elided Go output must not return partial counts: got p=%d f=%d ok=%v", p, f, ok)
	}

	// Full sessionMapper.recordCheckCall -> summarizeTurnChecks pipeline must report
	// honest "Test command passed" with nil PassedCount.
	m := newSessionMapper(nil, Session{ID: "s1", ThreadID: "t1"}, time.Now(), nil, nil)
	m.recordCheckCall("c_elide", "exec", "go test -v ./...", true, elidedGoVerbose)
	checks := summarizeTurnChecks(m.checkCalls)
	if checks.Status != "passed" || checks.Summary != "Test command passed" || checks.PassedCount != nil {
		t.Fatalf("elided exec check = %+v, want passed / 'Test command passed' / PassedCount=nil", checks)
	}

	// Also verify sandbox exec's elision marker (sandbox_wiring.go:154: `head+tail kept]`).
	sandboxElidedGo := strings.Join([]string{
		"=== RUN   TestSandboxFirst",
		"--- PASS: TestSandboxFirst (0.00s)",
		"",
		"...[truncated 12288 bytes — head+tail kept]...",
		"",
		"=== RUN   TestSandboxLast",
		"--- PASS: TestSandboxLast (0.00s)",
		"PASS",
		"ok  \texample.com/pkg\t0.31s",
		"[exec:landlock | exit:0 | 0.3s]",
	}, "\n")
	if !hasExecTruncationMarker(sandboxElidedGo) {
		t.Fatalf("hasExecTruncationMarker failed to detect sandbox_wiring.go elision marker")
	}
	if p, f, ok := parseStructuredTestCounts(sandboxElidedGo, false); ok || p != 0 || f != 0 {
		t.Fatalf("sandbox-elided Go output must not return partial counts: got p=%d f=%d ok=%v", p, f, ok)
	}
	mSandbox := newSessionMapper(nil, Session{ID: "s2", ThreadID: "t1"}, time.Now(), nil, nil)
	mSandbox.recordCheckCall("c_sandbox_elide", "exec", "go test -v ./...", true, sandboxElidedGo)
	checksSandbox := summarizeTurnChecks(mSandbox.checkCalls)
	if checksSandbox.Status != "passed" || checksSandbox.Summary != "Test command passed" || checksSandbox.PassedCount != nil {
		t.Fatalf("sandbox-elided exec check = %+v, want passed / 'Test command passed' / PassedCount=nil", checksSandbox)
	}

	// Also verify capture-limit drop notice from pkg/tools/exec.go:399 blocks partial counts.
	captureDroppedGo := strings.Join([]string{
		"--- PASS: TestOne (0.00s)",
		"PASS",
		"[exit:0 | 1.2s | 1048576 bytes]",
		"[exec: output past the first 524288 bytes was not kept (524288 bytes dropped)]",
	}, "\n")
	if p, f, ok := parseStructuredTestCounts(captureDroppedGo, false); ok || p != 0 || f != 0 {
		t.Fatalf("capture-dropped Go output must not return partial counts: got p=%d f=%d ok=%v", p, f, ok)
	}
}
