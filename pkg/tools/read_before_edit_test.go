package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Scenario 2: edit without a prior read is refused with coaching.
func TestEditWithoutReadIsCoached(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "hello world")
	ClearReadState("s")
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "f.txt", "old_str": "hello", "new_str": "hi", "_session_id": "s",
	})
	if res.Error == "" {
		t.Fatal("edit without read should be refused")
	}
	if !strings.Contains(res.Error, "read-before-edit") || !strings.Contains(res.Error, "have not read") {
		t.Errorf("expected read-before-edit coaching, got: %s", res.Error)
	}
	// The file must be untouched.
	b, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(b) != "hello world" {
		t.Errorf("file must not change on a refused edit, got %q", string(b))
	}
	ClearReadState("s")
}

// Read then edit succeeds.
func TestReadThenEditSucceeds(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "hello world")
	ClearReadState("s")
	NewReadTool(dir).Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "f.txt", "old_str": "hello", "new_str": "hi", "_session_id": "s",
	})
	if res.Error != "" {
		t.Fatalf("read-then-edit should succeed, got: %s", res.Error)
	}
	ClearReadState("s")
}

// H1-A: two edits with no interleaved read — the second SUCCEEDS. A successful
// edit refreshes the recorded hash to the exact bytes written, so the agent's
// own consecutive edits do not demand a re-read of an 8,600-line file.
func TestSecondEditWithoutRereadSucceeds(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "hello world")
	ClearReadState("s")
	read, edit := NewReadTool(dir), NewEditTool(dir)
	read.Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	if res := edit.Execute(map[string]interface{}{"path": "f.txt", "old_str": "hello", "new_str": "hi", "_session_id": "s"}); res.Error != "" {
		t.Fatalf("first edit should succeed: %s", res.Error)
	}
	res := edit.Execute(map[string]interface{}{"path": "f.txt", "old_str": "world", "new_str": "earth", "_session_id": "s"})
	if res.Error != "" {
		t.Fatalf("second self-edit without a re-read must succeed (own-write refresh), got: %s", res.Error)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(b) != "hi earth" {
		t.Errorf("expected %q, got %q", "hi earth", string(b))
	}
	ClearReadState("s")
}

// An edit after the agent's own write succeeds without a re-read.
func TestEditAfterOwnEditOnWrittenFileSucceeds(t *testing.T) {
	dir := t.TempDir()
	ClearReadState("s")
	write, edit := NewWriteTool(dir), NewEditTool(dir)
	if res := write.Execute(map[string]interface{}{"path": "f.txt", "content": "alpha beta", "_session_id": "s"}); res.Error != "" {
		t.Fatalf("write failed: %s", res.Error)
	}
	if res := edit.Execute(map[string]interface{}{"path": "f.txt", "old_str": "alpha", "new_str": "omega", "_session_id": "s"}); res.Error != "" {
		t.Fatalf("edit after own write should succeed without re-read, got: %s", res.Error)
	}
	if res := edit.Execute(map[string]interface{}{"path": "f.txt", "old_str": "beta", "new_str": "gamma", "_session_id": "s"}); res.Error != "" {
		t.Fatalf("second consecutive edit should succeed without re-read, got: %s", res.Error)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(b) != "omega gamma" {
		t.Errorf("expected %q, got %q", "omega gamma", string(b))
	}
	ClearReadState("s")
}

// External protection is kept: a disk change by something OTHER than this
// session's read/edit is still refused with the stale error.
func TestExternalMutationAfterSelfEditRejects(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "hello world")
	ClearReadState("s")
	read, edit := NewReadTool(dir), NewEditTool(dir)
	read.Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	if res := edit.Execute(map[string]interface{}{"path": "f.txt", "old_str": "hello", "new_str": "hi", "_session_id": "s"}); res.Error != "" {
		t.Fatalf("first edit should succeed: %s", res.Error)
	}
	seedFile(t, dir, "f.txt", "hi changed world") // external change after own edit
	res := edit.Execute(map[string]interface{}{"path": "f.txt", "old_str": "world", "new_str": "earth", "_session_id": "s"})
	if res.Error == "" || !strings.Contains(res.Error, "changed since") {
		t.Errorf("external mutation after self-edit must be rejected with 'changed since', got: %s", res.Error)
	}
	// Re-reading clears it, and the edit then works.
	read.Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	if res := edit.Execute(map[string]interface{}{"path": "f.txt", "old_str": "world", "new_str": "earth", "_session_id": "s"}); res.Error != "" {
		t.Fatalf("edit after re-read should succeed: %s", res.Error)
	}
	ClearReadState("s")
}

// H1-A batched multi-edit: sequential non-overlapping edits applied in order.
func TestEditBatchSuccess(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "alpha beta gamma")
	ClearReadState("s")
	NewReadTool(dir).Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "f.txt", "_session_id": "s",
		"edits": []interface{}{
			map[string]interface{}{"old_str": "alpha", "new_str": "omega"},
			map[string]interface{}{"old_str": "beta", "new_str": ""},
			map[string]interface{}{"old_str": "gamma", "new_str": "delta"},
		},
	})
	if res.Error != "" {
		t.Fatalf("batch edit should succeed: %s", res.Error)
	}
	if !strings.Contains(res.Output, "3 edits") {
		t.Errorf("output should report the edit count, got: %q", res.Output)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(b) != "omega  delta" {
		t.Errorf("expected %q, got %q", "omega  delta", string(b))
	}
	ClearReadState("s")
}

// Atomic rollback: when edit #2 fails, nothing is written — the file keeps the
// original bytes and the error names the failing index.
func TestEditBatchAtomicRollback(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "alpha beta gamma")
	ClearReadState("s")
	NewReadTool(dir).Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "f.txt", "_session_id": "s",
		"edits": []interface{}{
			map[string]interface{}{"old_str": "alpha", "new_str": "omega"},
			map[string]interface{}{"old_str": "NOT_PRESENT", "new_str": "x"},
			map[string]interface{}{"old_str": "gamma", "new_str": "delta"},
		},
	})
	if res.Error == "" {
		t.Fatal("batch with failing edit #2 must be rejected")
	}
	if !strings.Contains(res.Error, "edit #2 of 3") {
		t.Errorf("error must name the failing edit index, got: %s", res.Error)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(b) != "alpha beta gamma" {
		t.Errorf("no partial changes may reach disk, got %q", string(b))
	}
	// The read state must be untouched, so a corrected edit still works.
	res2 := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "f.txt", "_session_id": "s",
		"old_str": "alpha", "new_str": "omega",
	})
	if res2.Error != "" {
		t.Errorf("follow-up single edit should still work after a rejected batch: %s", res2.Error)
	}
	ClearReadState("s")
}

// An edit in a batch may target text an EARLIER edit in the same batch produced
// (the batch applies against the evolving buffer).
func TestEditBatchSequentialDependentEdits(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "one two")
	ClearReadState("s")
	NewReadTool(dir).Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "f.txt", "_session_id": "s",
		"edits": []interface{}{
			map[string]interface{}{"old_str": "one two", "new_str": "one twenty two"},
			map[string]interface{}{"old_str": "twenty two", "new_str": "22"},
		},
	})
	if res.Error != "" {
		t.Fatalf("dependent batch edits should succeed: %s", res.Error)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(b) != "one 22" {
		t.Errorf("expected %q, got %q", "one 22", string(b))
	}
	ClearReadState("s")
}

// replace_all replaces every occurrence.
func TestEditBatchReplaceAll(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "cat dog cat bird cat")
	ClearReadState("s")
	NewReadTool(dir).Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "f.txt", "_session_id": "s",
		"edits": []interface{}{
			map[string]interface{}{"old_str": "cat", "new_str": "otter", "replace_all": true},
		},
	})
	if res.Error != "" {
		t.Fatalf("replace_all batch edit should succeed: %s", res.Error)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(b) != "otter dog otter bird otter" {
		t.Errorf("expected all replaced, got %q", string(b))
	}
	ClearReadState("s")
}

// Backwards compatibility: the single old_str/new_str shape still works.
func TestEditSingleShapeBackwardsCompatible(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "hello world")
	ClearReadState("s")
	NewReadTool(dir).Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	tool := NewEditTool(dir)
	res := tool.Execute(map[string]interface{}{"path": "f.txt", "old_str": "hello", "new_str": "hi", "_session_id": "s"})
	if res.Error != "" {
		t.Fatalf("single edit should succeed: %s", res.Error)
	}
	if !strings.Contains(res.Output, "replaced") {
		t.Errorf("single edit output should report the replacement, got: %q", res.Output)
	}
	ClearReadState("s")
}

// Mutually exclusive / missing payload shapes are rejected.
func TestEditBatchValidation(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "hello world")
	tool := NewEditTool(dir)
	for name, args := range map[string]map[string]interface{}{
		"both": {
			"path": "f.txt", "old_str": "hello", "new_str": "hi",
			"edits": []interface{}{map[string]interface{}{"old_str": "world", "new_str": "earth"}},
		},
		"neither":     {"path": "f.txt"},
		"empty":       {"path": "f.txt", "edits": []interface{}{}},
		"not-array":   {"path": "f.txt", "edits": "alpha"},
		"bad-elem":    {"path": "f.txt", "edits": []interface{}{"alpha"}},
		"missing-new": {"path": "f.txt", "edits": []interface{}{map[string]interface{}{"old_str": "a"}}},
	} {
		res := tool.Execute(args)
		if res.Error == "" {
			t.Errorf("%s: should be rejected", name)
		}
	}
	// A rejected validation error must not touch the file.
	b, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(b) != "hello world" {
		t.Errorf("validation failures must not touch the file, got %q", string(b))
	}
}

// A successful batch must not leave the file read-stale either.
func TestEditAfterOwnBatchSucceeds(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "alpha beta")
	ClearReadState("s")
	NewReadTool(dir).Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	tool := NewEditTool(dir)
	if res := tool.Execute(map[string]interface{}{
		"path": "f.txt", "_session_id": "s",
		"edits": []interface{}{map[string]interface{}{"old_str": "alpha", "new_str": "omega"}},
	}); res.Error != "" {
		t.Fatalf("batch edit should succeed: %s", res.Error)
	}
	if res := tool.Execute(map[string]interface{}{"path": "f.txt", "old_str": "beta", "new_str": "gamma", "_session_id": "s"}); res.Error != "" {
		t.Fatalf("edit after own batch edit should not demand a re-read: %s", res.Error)
	}
	ClearReadState("s")
}

// A file changed on disk since it was read is refused until re-read.
func TestEditStaleAfterExternalChange(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "hello world")
	ClearReadState("s")
	NewReadTool(dir).Execute(map[string]interface{}{"path": "f.txt", "_session_id": "s"})
	seedFile(t, dir, "f.txt", "hello changed world") // external change after read
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "f.txt", "old_str": "hello", "new_str": "hi", "_session_id": "s",
	})
	if res.Error == "" || !strings.Contains(res.Error, "changed since") {
		t.Errorf("stale read should be refused with 'changed since', got: %s", res.Error)
	}
	ClearReadState("s")
}

// Write establishes ground truth, so an immediate edit does not demand a read.
func TestWriteThenEditSucceeds(t *testing.T) {
	dir := t.TempDir()
	ClearReadState("s")
	NewWriteTool(dir).Execute(map[string]interface{}{"path": "f.txt", "content": "hello world", "_session_id": "s"})
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "f.txt", "old_str": "hello", "new_str": "hi", "_session_id": "s",
	})
	if res.Error != "" {
		t.Fatalf("write-then-edit should succeed, got: %s", res.Error)
	}
	ClearReadState("s")
}

// Without a session id, enforcement is disabled entirely (non-session callers).
func TestEditWithoutSessionSkipsEnforcement(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "hello world")
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "f.txt", "old_str": "hello", "new_str": "hi", // no _session_id
	})
	if res.Error != "" {
		t.Fatalf("no-session edit must behave as before (no read-before-edit): %s", res.Error)
	}
}
