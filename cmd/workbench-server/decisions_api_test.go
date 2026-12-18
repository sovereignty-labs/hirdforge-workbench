package main

import (
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// --- approval queue REST (policy contract §7, Task 3.2) -----------------------

// waitPendingDecision polls the thread's queue until a pending record
// appears (the session is blocked inside the policy's Decide).
func waitPendingDecision(t *testing.T, h *testServer, tid string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
		if code != http.StatusOK {
			t.Fatalf("GET held: status = %d, body = %v", code, body)
		}
		for _, rec := range heldRecords(t, body) {
			if str(rec, "status") == statusPending {
				return rec
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no pending decision appeared on the thread's queue")
	return nil
}

func heldRecords(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	arr, ok := body["decisions"].([]any)
	if !ok {
		t.Fatalf("held response has no decisions array: %v", body)
	}
	out := make([]map[string]any, 0, len(arr))
	for _, v := range arr {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("decision is not an object: %v", v)
		}
		out = append(out, m)
	}
	return out
}

// dataDirEntries is the file inventory of the server's data dir (the
// absence-of-side-effect check's baseline).
func dataDirEntries(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func TestHeldQueueLifecycleOverREST(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := heldStub(t, "exec", `{"command":"git push origin main"}`, "done")
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// An empty queue is an empty list, never null.
	code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
	if code != http.StatusOK || len(heldRecords(t, body)) != 0 {
		t.Fatalf("initial queue: status = %d, body = %v, want empty list", code, body)
	}

	// The decision lifecycle persists to the existing state.sqlite (Phase 4:
	// approval_records + events rows) but must create no new files in the
	// data dir.
	before := dataDirEntries(t, h.dataDir)

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": "push it", "mode": "standard"})
	if code != http.StatusAccepted {
		t.Fatalf("start: status = %d, body = %v", code, ses)
	}
	sid := str(ses, "id")

	pend := waitPendingDecision(t, h, tid)
	did := str(pend, "id")
	if str(pend, "rule") != ruleExecPush || str(pend, "mode") != modeStandard ||
		str(pend, "session_id") != sid || str(pend, "thread_id") != tid || str(pend, "created_at") == "" {
		t.Fatalf("pending record = %v, want the exec.push hold with its evidence fields", pend)
	}
	if obj(pend, "args")["command"] != "git push origin main" {
		t.Fatalf("pending record args = %v", obj(pend, "args"))
	}

	// Approve over REST: 200 the decided record.
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+did+"/decision",
		map[string]any{"verdict": "approve"})
	if code != http.StatusOK || str(body, "status") != statusApproved ||
		str(body, "verdict") != decisionApprove || str(body, "decided_at") == "" {
		t.Fatalf("approve: status = %d, body = %v", code, body)
	}

	// A double-click is not a double-approval: 409, exactly the contract's
	// body, and the record is not rewritten.
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+did+"/decision",
		map[string]any{"verdict": "reject", "reason": "too late"})
	if code != http.StatusConflict || str(body, "code") != "conflict" || str(body, "error") != "decision already recorded" {
		t.Fatalf("double decision: status = %d, body = %v", code, body)
	}

	// Unknown id → 404; unknown thread → 404.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/d_999_none/decision", map[string]any{"verdict": "approve"})
	if code != http.StatusNotFound {
		t.Fatalf("unknown decision id: status = %d, want 404", code)
	}
	code, _ = h.reqJSON(http.MethodGet, "/api/v1/threads/t_999/held", nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown thread: status = %d, want 404", code)
	}

	// The session resumes with the approval and reaches terminal; the
	// record survives the session's terminal transition (it is the audit
	// trail, contract §3).
	waitTerminal(t, h, sid)
	code, body = h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
	recs := heldRecords(t, body)
	if len(recs) != 1 || str(recs[0], "status") != statusApproved || str(recs[0], "id") != did {
		t.Fatalf("queue after terminal = %v, want the approved record", recs)
	}
	outcome := obj(recs[0], "outcome")
	if outcome == nil || outcome["ran"] != true {
		t.Fatalf("outcome = %v, want ran=true (the approved effect ran)", outcome)
	}

	// Absence of side effects (the pattern the codebase preserves): nothing
	// new on disk, and no key material in the record.
	after := dataDirEntries(t, h.dataDir)
	if !sameStrings(before, after) {
		t.Errorf("data dir changed during the decision lifecycle:\n before %v\n after  %v", before, after)
	}
	resp, err := http.Get(h.ts.URL + "/api/v1/threads/" + tid + "/held")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(raw), "test-key") {
		t.Error("the decision queue leaks the inference API key")
	}
}

func TestHeldQueueDecisionValidation(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := heldStub(t, "exec", `{"command":"git push origin main"}`, "done")
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "push it"})
	sid := str(ses, "id")
	pend := waitPendingDecision(t, h, tid)
	did := str(pend, "id")

	// reject requires a reason (it is shown to the model as the denial).
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+did+"/decision",
		map[string]any{"verdict": "reject"})
	if code != http.StatusBadRequest || str(body, "code") != "invalid" {
		t.Fatalf("reject without reason: status = %d, body = %v, want 400 invalid", code, body)
	}
	// modify requires modified_args (a full replacement of args).
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+did+"/decision",
		map[string]any{"verdict": "modify"})
	if code != http.StatusBadRequest || str(body, "code") != "invalid" {
		t.Fatalf("modify without args: status = %d, body = %v, want 400 invalid", code, body)
	}
	// an unknown verdict is invalid, and the hold is still pending after
	// every rejected request.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+did+"/decision",
		map[string]any{"verdict": "maybe"})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown verdict: status = %d, want 400", code)
	}
	if rec := waitPendingDecision(t, h, tid); str(rec, "status") != statusPending || str(rec, "id") != did {
		t.Fatalf("invalid requests must not settle the hold; record = %v", rec)
	}

	// A modify records the full replacement: what runs is exactly what is
	// recorded (contract §7).
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+did+"/decision",
		map[string]any{"verdict": "modify", "modified_args": map[string]any{"command": "git status"}})
	if code != http.StatusOK || str(body, "status") != statusModified {
		t.Fatalf("modify: status = %d, body = %v", code, body)
	}
	if got := obj(body, "modified_args"); got == nil || got["command"] != "git status" {
		t.Fatalf("modified_args = %v, want the edited command", got)
	}
	if got := obj(body, "args"); got["command"] != "git push origin main" {
		t.Fatalf("record args = %v, want the original (the edit lives in modified_args)", got)
	}

	// The session runs the edited command and reaches terminal with the
	// record intact.
	waitTerminal(t, h, sid)
	code, body = h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
	recs := heldRecords(t, body)
	if len(recs) != 1 || str(recs[0], "status") != statusModified {
		t.Fatalf("queue after terminal = %v, want the modified record", recs)
	}
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
