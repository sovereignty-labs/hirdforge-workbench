package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// TestParseEditBatchStringifiedJSON: local models obey the wire and serialize
// `edits` as a JSON STRING. A stringified array decodes and applies; a
// stringified single object wraps as a one-element list; empty and invalid
// strings error clearly; the file is untouched on rejection.
func TestParseEditBatchStringifiedJSON(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "alpha\nbeta\ngamma\n")
	tool := NewEditTool(dir)
	const sess = "edits-string-sess"
	ClearReadState(sess)
	t.Cleanup(func() { ClearReadState(sess) })
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "f.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}

	// Stringified array — the exact failure mode from live logs.
	if errOut, out := runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path":        "f.txt",
		"edits":       `[{"old_str":"alpha","new_str":"ALPHA"},{"old_str":"gamma","new_str":"GAMMA"}]`,
		"_session_id": sess,
	}); errOut != "" {
		t.Fatalf("stringified edits rejected: %s (out=%q)", errOut, out)
	} else if !strings.Contains(out, "applied 2 edits") {
		t.Errorf("stringified edits output = %q, want applied-2-edits summary", out)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(data) != "ALPHA\nbeta\nGAMMA\n" {
		t.Fatalf("file after stringified batch = %q", string(data))
	}

	// Stringified single object wraps as a one-element list.
	if errOut, _ := runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path":        "f.txt",
		"edits":       `{"old_str":"beta","new_str":"BETA"}`,
		"_session_id": sess,
	}); errOut != "" {
		t.Fatalf("stringified single-object edits rejected: %s", errOut)
	}
	data, _ = os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(data) != "ALPHA\nBETA\nGAMMA\n" {
		t.Fatalf("file after stringified single object = %q", string(data))
	}

	// Invalid JSON and wrong shapes error clearly, file untouched.
	reseed := func() { seedFile(t, dir, "f.txt", "alpha\nbeta\ngamma\n") }
	for _, tc := range []struct{ name, edits, want string }{
		{"invalid json", `[{"old_str": "alpha",`, "not valid JSON"},
		{"empty string", "   ", "empty string"},
		{"json empty array", "[]", "at least one edit"},
		{"json scalar", `"hello"`, "must be an array"},
		{"json number", `42`, "must be an array"},
	} {
		reseed()
		errOut, _ := runEditThroughSchemaValidator(t, tool, map[string]interface{}{
			"path": "f.txt", "edits": tc.edits, "_session_id": sess,
		})
		if !strings.Contains(errOut, tc.want) {
			t.Errorf("%s: error = %q, want substring %q", tc.name, errOut, tc.want)
		}
		data, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
		if string(data) != "alpha\nbeta\ngamma\n" {
			t.Errorf("%s: file changed on rejected edits: %q", tc.name, string(data))
		}
	}
}

// TestParseEditBatchSingleObjectAndAliases: a bare single edit OBJECT (not a
// slice) wraps as a one-element list, and old_string/new_string alias
// old_str/new_str — only when the canonical key is absent. replace_all accepts
// bool or the strings "true"/"false". Strictness survives: canonical keys win,
// both-shapes and missing keys still error.
func TestParseEditBatchSingleObjectAndAliases(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "a.txt", "one\ntwo\ntwo\n")
	tool := NewEditTool(dir)
	const sess = "edits-alias-sess"
	ClearReadState(sess)
	t.Cleanup(func() { ClearReadState(sess) })

	// Single edit object (not a slice), with old_string/new_string aliases and
	// stringified replace_all.
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "a.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}
	errOut, out := runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path": "a.txt",
		"edits": map[string]interface{}{
			"old_string": "two", "new_string": "2", "replace_all": "true",
		},
		"_session_id": sess,
	})
	if errOut != "" {
		t.Fatalf("single-object edits with aliases rejected: %s", errOut)
	}
	if !strings.Contains(out, "Edited") {
		t.Errorf("single-object edits output = %q, want an edit summary", out)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
	if string(data) != "one\n2\n2\n" {
		t.Fatalf("file after aliased replace_all=%q = %q", "true", string(data))
	}

	// Canonical keys win over aliases even when both are present.
	seedFile(t, dir, "b.txt", "unique-needle x\n")
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "b.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}
	if errOut, _ := runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path": "b.txt",
		"edits": []interface{}{map[string]interface{}{
			"old_str": "needle", "new_str": "NEEDLE", "old_string": "zzz", "new_string": "W",
		}},
		"_session_id": sess,
	}); errOut != "" {
		t.Fatalf("canonical-over-alias edit rejected: %s", errOut)
	}
	data, _ = os.ReadFile(filepath.Join(dir, "b.txt"))
	if string(data) != "unique-NEEDLE x\n" {
		t.Fatalf("file = %q, want canonical old_str/new_str to win", string(data))
	}

	// Aliases in the single-edit (non-batch) shape also work.
	seedFile(t, dir, "c.txt", "hello\n")
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "c.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}
	if res := tool.Execute(map[string]interface{}{
		"path": "c.txt", "old_string": "hello", "new_string": "bye", "_session_id": sess,
	}); res.Error != "" {
		t.Fatalf("single-edit old_string/new_string aliases rejected: %s", res.Error)
	}
	data, _ = os.ReadFile(filepath.Join(dir, "c.txt"))
	if string(data) != "bye\n" {
		t.Errorf("file after aliased single edit = %q", string(data))
	}

	// Strictness: missing new key (alias present but new_str missing entirely),
	// and a non-bool non-string replace_all.
	seedFile(t, dir, "d.txt", "aaa\n")
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "d.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}
	for _, tc := range []struct {
		name, want string
		args       map[string]interface{}
	}{
		{"missing new key", "new_str is required", map[string]interface{}{
			"path": "d.txt", "edits": []interface{}{map[string]interface{}{"old_str": "aaa"}}, "_session_id": sess,
		}},
		{"bad replace_all type", "replace_all", map[string]interface{}{
			"path": "d.txt", "edits": []interface{}{map[string]interface{}{
				"old_str": "aaa", "new_str": "b", "replace_all": 5,
			}}, "_session_id": sess,
		}},
		{"bad replace_all string", "replace_all", map[string]interface{}{
			"path": "d.txt", "edits": []interface{}{map[string]interface{}{
				"old_str": "aaa", "new_str": "b", "replace_all": "yes",
			}}, "_session_id": sess,
		}},
	} {
		errOut, _ := runEditThroughSchemaValidator(t, tool, tc.args)
		if !strings.Contains(errOut, tc.want) {
			t.Errorf("%s: error = %q, want substring %q", tc.name, errOut, tc.want)
		}
	}

	// Both shapes still error even when the batch is a string.
	errOut, _ = runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path": "d.txt", "old_str": "aaa", "new_str": "b",
		"edits": `[{"old_str":"aaa","new_str":"b"}]`, "_session_id": sess,
	})
	if !strings.Contains(errOut, "not both") {
		t.Errorf("stringified batch + old_str: error = %q, want 'not both'", errOut)
	}
}

// TestEditToolParameterSchemasShape: the declared schema for `edits` is a real
// typed array with items/properties/required (OpenAI/llama.cpp need "items" on
// arrays) — and the tool implements ParameterSchemaProvider.
func TestEditToolParameterSchemasShape(t *testing.T) {
	var tool Tool = NewEditTool(t.TempDir())
	provider, ok := tool.(ParameterSchemaProvider)
	if !ok {
		t.Fatal("EditTool must implement ParameterSchemaProvider")
	}
	schemas := provider.ParameterSchemas()
	edits, ok := schemas["edits"]
	if !ok {
		t.Fatalf("ParameterSchemas missing 'edits' (have %v)", schemas)
	}
	if edits.Type != "array" {
		t.Errorf("edits.Type = %q, want array", edits.Type)
	}
	if edits.Items == nil {
		t.Fatal("edits.Items must be set (llama.cpp requires items on arrays)")
	}
	if edits.Items.Type != "object" {
		t.Errorf("edits.Items.Type = %q, want object", edits.Items.Type)
	}
	for _, k := range []string{"old_str", "new_str"} {
		p, ok := edits.Items.Properties[k]
		if !ok || p.Type != "string" {
			t.Errorf("edits.Items.Properties[%q] = %+v, want string", k, p)
		}
	}
	ra, ok := edits.Items.Properties["replace_all"]
	if !ok || ra.Type != "boolean" {
		t.Errorf("edits.Items.Properties[replace_all] = %+v, want boolean", ra)
	}
	joined := strings.Join(edits.Items.Required, ",")
	if joined != "old_str,new_str" && joined != "new_str,old_str" {
		t.Errorf("edits.Items.Required = %v, want [old_str new_str]", edits.Items.Required)
	}
	// old_str/new_str single-edit keys stay typed strings.
	if schemas["old_str"].Type != "string" || schemas["new_str"].Type != "string" {
		t.Errorf("old_str/new_str schema types = %q/%q", schemas["old_str"].Type, schemas["new_str"].Type)
	}
	// The whole schema must serialize as valid JSON with the typed shape.
	raw, err := json.Marshal(edits)
	if err != nil {
		t.Fatalf("marshal edits schema: %v", err)
	}
	var back map[string]interface{}
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal edits schema: %v", err)
	}
	if back["type"] != "array" || back["items"] == nil {
		t.Errorf("serialized schema = %s, want type array with items", raw)
	}
}

// TestExecToolParameterSchema: timeout_sec is declared integer.
func TestExecToolParameterSchema(t *testing.T) {
	var tool Tool = NewExecTool()
	provider, ok := tool.(ParameterSchemaProvider)
	if !ok {
		t.Fatal("ExecTool must implement ParameterSchemaProvider")
	}
	if s := provider.ParameterSchemas()["timeout_sec"]; s.Type != "integer" {
		t.Errorf("timeout_sec schema = %+v, want integer", s)
	}
}

// TestReadScopePersistsAcrossScopesAndDriftInvalidates: the read-before-edit
// record lives under the ReadScope (thread id), not the per-call session, so a
// second turn with a DIFFERENT session id still passes; external drift still
// invalidates; ClearReadState wipes the scope.
func TestReadScopePersistsAcrossScopesAndDriftInvalidates(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "alpha\nbeta\n")
	const scope = "read-scope-thread-1"
	ClearReadState(scope)
	t.Cleanup(func() { ClearReadState(scope) })

	// Turn 1: a ReadTool with the thread scope records the read under the
	// scope, ignoring the per-call session id entirely.
	reader := &ReadTool{WorkDir: dir, ReadScope: scope}
	if res := reader.Execute(map[string]interface{}{"path": "f.txt", "_session_id": "turn-1-sess"}); res.Error != "" {
		t.Fatalf("scoped read failed: %s", res.Error)
	}

	// Turn 2: a NEW session (fresh processor would clear per-turn state), but
	// the same ReadScope — the edit must pass without a re-read.
	editor := &EditTool{WorkDir: dir, ReadScope: scope}
	if errOut, _ := runEditThroughSchemaValidator(t, editor, map[string]interface{}{
		"path": "f.txt", "old_str": "alpha", "new_str": "ALPHA", "_session_id": "turn-2-sess",
	}); errOut != "" {
		t.Fatalf("cross-turn edit under shared ReadScope rejected: %s", errOut)
	}

	// External drift: the file changes on disk without this scope reading or
	// writing it — the edit MUST fail with the stale-content error.
	seedFile(t, dir, "f.txt", "alpha\nBETA\n")
	errOut, _ := runEditThroughSchemaValidator(t, editor, map[string]interface{}{
		"path": "f.txt", "old_str": "ALPHA", "new_str": "A", "_session_id": "turn-3-sess",
	})
	if !strings.Contains(errOut, "read") || !strings.Contains(errOut, "chang") {
		t.Errorf("external-drift edit error = %q, want read-before-edit/staleness wording", errOut)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(data) != "alpha\nBETA\n" {
		t.Errorf("file changed despite stale edit: %q", string(data))
	}

	// ClearReadState(scope) wipes the scope entirely: an unread file errors.
	ClearReadState(scope)
	errOut, _ = runEditThroughSchemaValidator(t, editor, map[string]interface{}{
		"path": "f.txt", "old_str": "alpha", "new_str": "A", "_session_id": "turn-4-sess",
	})
	if errOut == "" {
		t.Errorf("edit after ClearReadState succeeded, want read-before-edit failure")
	}
}

// TestReadScopeBoundedEviction: the scope store is strictly bounded — beyond
// maxReadStateScopes the oldest scope is evicted FIFO, RAM never grows past
// the cap.
func TestReadScopeBoundedEviction(t *testing.T) {
	resetReadStateForTest()
	t.Cleanup(resetReadStateForTest)
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "x\n")

	// Overflow the cap by one scope.
	for i := 0; i <= maxReadStateScopes; i++ {
		sessionReads.record("s"+strconv.Itoa(i), filepath.Join(dir, "f.txt"), "deadbeef")
	}
	if got := sessionReads.scopeCount(); got > maxReadStateScopes {
		t.Fatalf("scopeCount = %d, want <= %d (bounded eviction)", got, maxReadStateScopes)
	}
	// The oldest scope (s0) was evicted; a newer one survives.
	if _, known := sessionReads.status("s0", filepath.Join(dir, "f.txt"), "deadbeef"); known {
		t.Errorf("oldest scope s0 survived eviction, want FIFO evict")
	}
	newest := "s" + strconv.Itoa(maxReadStateScopes)
	if _, known := sessionReads.status(newest, filepath.Join(dir, "f.txt"), "deadbeef"); !known {
		t.Errorf("newest scope evicted, want it present")
	}
	// ClearReadState also removes the scope from the eviction order.
	ClearReadState(newest)
	if _, known := sessionReads.status(newest, filepath.Join(dir, "f.txt"), "deadbeef"); known {
		t.Errorf("cleared scope still known")
	}
}

// TestEditMismatchHints: an ambiguous match names up to 5 line numbers with
// snippets; a not-found match appends the nearest approximate block with ±3
// surrounding lines; unrelated text gets no noise.
func TestEditMismatchHints(t *testing.T) {
	dir := t.TempDir()
	tool := NewEditTool(dir)
	const sess = "hint-sess"
	ClearReadState(sess)
	t.Cleanup(func() { ClearReadState(sess) })

	// Ambiguous: "dup" appears on lines 2 and 5 of a 6-line file.
	ambiguous := "line one\ndup here\nline three\nline four\ndup again\nline six\n"
	seedFile(t, dir, "amb.txt", ambiguous)
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "amb.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}
	errOut, _ := runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path": "amb.txt", "old_str": "dup", "new_str": "x", "_session_id": sess,
	})
	if !strings.Contains(errOut, "matches 2 places") {
		t.Fatalf("ambiguous error = %q", errOut)
	}
	for _, want := range []string{"L2", "L5", "dup here", "dup again"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("ambiguous error missing %q: %q", want, errOut)
		}
	}

	// Not found but a near-miss exists: the file has `return fmt.Errorf("x")`
	// on line 3 and the model wants `return fmt.Errorf("y")` with the wrong
	// shape. The hint should point at line 3.
	near := "package p\n\nfunc f() {\n\treturn fmt.Errorf(\"x\")\n}\n"
	seedFile(t, dir, "near.txt", near)
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "near.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}
	errOut, _ = runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path":        "near.txt",
		"old_str":     "\treturn fmt.Errorf(\"x\");\n",
		"new_str":     "\treturn fmt.Errorf(\"y\");\n",
		"_session_id": sess,
	})
	if !strings.Contains(errOut, "not found") {
		t.Fatalf("not-found error = %q", errOut)
	}
	if !strings.Contains(errOut, "Nearest match") || !strings.Contains(errOut, "L4") {
		t.Errorf("nearest-match hint missing L4: %q", errOut)
	}
	if !strings.Contains(errOut, "fmt.Errorf") {
		t.Errorf("nearest-match snippet missing content: %q", errOut)
	}

	// Unrelated old_str gets no nearest-match noise.
	seedFile(t, dir, "unrel.txt", "package p\n\nconst N = 1\n")
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "unrel.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}
	errOut, _ = runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path":        "unrel.txt",
		"old_str":     "func totallyDifferent() {\n\tprintln(\"nothing like this\")\n}\n",
		"new_str":     "// replaced\n",
		"_session_id": sess,
	})
	if strings.Contains(errOut, "Nearest match") {
		t.Errorf("unrelated old_str should not produce a nearest-match hint, got: %q", errOut)
	}

	// Positive identifier similarity: return calculateTotal(items) vs return calculateTotal(values).
	seedFile(t, dir, "calc.txt", "package p\n\nfunc calc() int {\n\treturn calculateTotal(items)\n}\n")
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "calc.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}
	errOut, _ = runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path":        "calc.txt",
		"old_str":     "\treturn calculateTotal(values)",
		"new_str":     "\treturn calculateTotal(items)",
		"_session_id": sess,
	})
	if !strings.Contains(errOut, "Nearest match") || !strings.Contains(errOut, "L4") || !strings.Contains(errOut, "calculateTotal(items)") {
		t.Errorf("expected L4 nearest-match hint for calculateTotal(items), got: %q", errOut)
	}

	// Punctuation-only target ("{") must not produce a false-positive nearest match.
	errOut, _ = runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path":        "calc.txt",
		"old_str":     "{\n\t{\n}",
		"new_str":     "{}",
		"_session_id": sess,
	})
	if strings.Contains(errOut, "Nearest match") {
		t.Errorf("punctuation-only target should not produce a nearest-match hint, got: %q", errOut)
	}
}

// TestEditRejectsEmptyOldStrAndPreservesDeletes pins PR #265 Finding 2:
// empty old_str (including alias old_string and replace_all true/"true", in
// single or batch shapes) must fail cleanly without touching the file, while
// empty new_str continues to work for deletions.
func TestEditRejectsEmptyOldStrAndPreservesDeletes(t *testing.T) {
	dir := t.TempDir()
	const initial = "alpha\nbeta\ngamma\n"
	seedFile(t, dir, "e.txt", initial)
	tool := NewEditTool(dir)
	const sess = "empty-old-sess"
	ClearReadState(sess)
	t.Cleanup(func() { ClearReadState(sess) })
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "e.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}

	cases := []struct {
		name string
		args map[string]interface{}
	}{
		{"single empty old_str", map[string]interface{}{
			"path": "e.txt", "old_str": "", "new_str": "X", "_session_id": sess,
		}},
		{"single empty old_str replace_all bool", map[string]interface{}{
			"path": "e.txt", "old_str": "", "new_str": "X", "replace_all": true, "_session_id": sess,
		}},
		{"single empty old_string replace_all string", map[string]interface{}{
			"path": "e.txt", "old_string": "", "new_string": "X", "replace_all": "true", "_session_id": sess,
		}},
		{"batch empty old_str replace_all true", map[string]interface{}{
			"path": "e.txt", "_session_id": sess,
			"edits": []interface{}{
				map[string]interface{}{"old_str": "", "new_str": "X", "replace_all": true},
			},
		}},
		{"batch second item empty old_str atomic rollback", map[string]interface{}{
			"path": "e.txt", "_session_id": sess,
			"edits": []interface{}{
				map[string]interface{}{"old_str": "alpha", "new_str": "ALPHA"},
				map[string]interface{}{"old_string": "", "new_string": "X", "replace_all": "true"},
			},
		}},
	}
	for _, tc := range cases {
		res := tool.Execute(tc.args)
		if !strings.Contains(res.Error, "old_str must not be empty") {
			t.Errorf("%s: error = %q, want substring %q", tc.name, res.Error, "old_str must not be empty")
		}
		got, _ := os.ReadFile(filepath.Join(dir, "e.txt"))
		if string(got) != initial {
			t.Errorf("%s: file mutated to %q, want %q", tc.name, string(got), initial)
		}
	}

	// Empty new_str (deletion) remains valid in both single and batch shapes.
	if res := tool.Execute(map[string]interface{}{
		"path": "e.txt", "old_str": "beta\n", "new_str": "", "_session_id": sess,
	}); res.Error != "" {
		t.Fatalf("single deletion with empty new_str failed: %s", res.Error)
	}
	if res := tool.Execute(map[string]interface{}{
		"path": "e.txt", "_session_id": sess,
		"edits": []interface{}{map[string]interface{}{"old_str": "gamma\n", "new_str": ""}},
	}); res.Error != "" {
		t.Fatalf("batch deletion with empty new_str failed: %s", res.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "e.txt"))
	if string(got) != "alpha\n" {
		t.Errorf("after deletions = %q, want %q", string(got), "alpha\n")
	}
}

// TestEditNullAndMixedShapeValidation pins PR #265 Finding 6: explicit JSON
// null values, mixed-shape payloads with edits:null, invalid replace_all, and
// canonical-key precedence over aliases when canonical is null/non-string.
func TestEditNullAndMixedShapeValidation(t *testing.T) {
	dir := t.TempDir()
	const initial = "alpha\nbeta\n"
	seedFile(t, dir, "n.txt", initial)
	tool := NewEditTool(dir)
	const sess = "null-val-sess"
	ClearReadState(sess)
	t.Cleanup(func() { ClearReadState(sess) })
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "n.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}

	cases := []struct {
		name string
		args map[string]interface{}
		want string
	}{
		{
			name: "mixed shape with edits null",
			args: map[string]interface{}{"path": "n.txt", "old_str": "alpha", "new_str": "A", "edits": nil, "_session_id": sess},
			want: "not both",
		},
		{
			name: "mixed shape aliases with edits null",
			args: map[string]interface{}{"path": "n.txt", "old_string": "alpha", "new_string": "A", "edits": nil, "_session_id": sess},
			want: "not both",
		},
		{
			name: "edits null alone",
			args: map[string]interface{}{"path": "n.txt", "edits": nil, "_session_id": sess},
			want: "edits must be an array",
		},
		{
			name: "top-level replace_all null",
			args: map[string]interface{}{"path": "n.txt", "old_str": "alpha", "new_str": "A", "replace_all": nil, "_session_id": sess},
			want: "replace_all",
		},
		{
			name: "top-level replace_all invalid string",
			args: map[string]interface{}{"path": "n.txt", "old_str": "alpha", "new_str": "A", "replace_all": "invalid", "_session_id": sess},
			want: "replace_all",
		},
		{
			name: "top-level replace_all number",
			args: map[string]interface{}{"path": "n.txt", "old_str": "alpha", "new_str": "A", "replace_all": 123, "_session_id": sess},
			want: "replace_all",
		},
		{
			name: "batch replace_all null",
			args: map[string]interface{}{
				"path": "n.txt", "_session_id": sess,
				"edits": []interface{}{map[string]interface{}{"old_str": "alpha", "new_str": "A", "replace_all": nil}},
			},
			want: "replace_all",
		},
		{
			name: "single canonical old_str null does not fall back to old_string",
			args: map[string]interface{}{
				"path": "n.txt", "old_str": nil, "old_string": "alpha", "new_str": "A", "_session_id": sess,
			},
			want: "old_str must be a string",
		},
		{
			name: "single canonical old_str non-string does not fall back to old_string",
			args: map[string]interface{}{
				"path": "n.txt", "old_str": 42, "old_string": "alpha", "new_str": "A", "_session_id": sess,
			},
			want: "old_str must be a string",
		},
		{
			name: "single canonical new_str null does not fall back to new_string",
			args: map[string]interface{}{
				"path": "n.txt", "old_str": "alpha", "new_str": nil, "new_string": "A", "_session_id": sess,
			},
			want: "new_str must be a string",
		},
		{
			name: "batch canonical old_str null does not fall back to old_string",
			args: map[string]interface{}{
				"path": "n.txt", "_session_id": sess,
				"edits": []interface{}{map[string]interface{}{"old_str": nil, "old_string": "alpha", "new_str": "A"}},
			},
			want: "edits[0].old_str must be a string",
		},
		{
			name: "batch canonical new_str null does not fall back to new_string",
			args: map[string]interface{}{
				"path": "n.txt", "_session_id": sess,
				"edits": []interface{}{map[string]interface{}{"old_str": "alpha", "new_str": nil, "new_string": "A"}},
			},
			want: "edits[0].new_str must be a string",
		},
	}

	for _, tc := range cases {
		res := tool.Execute(tc.args)
		if !strings.Contains(res.Error, tc.want) {
			t.Errorf("%s: error = %q, want substring %q", tc.name, res.Error, tc.want)
		}
		got, _ := os.ReadFile(filepath.Join(dir, "n.txt"))
		if string(got) != initial {
			t.Errorf("%s: file mutated to %q", tc.name, string(got))
		}
	}
}

// TestEditAmbiguityAccurateLocations pins PR #265 Finding 4: ambiguity hints
// come directly from the matcher's authoritative locations (multiline without
// false-positive L1, rescue strategies, multiple hits on one line, leading
// blank lines, and CRLF files).
func TestEditAmbiguityAccurateLocations(t *testing.T) {
	dir := t.TempDir()
	tool := NewEditTool(dir)
	const sess = "ambig-loc-sess"
	ClearReadState(sess)
	t.Cleanup(func() { ClearReadState(sess) })

	runAmbig := func(name, content, oldStr string) string {
		t.Helper()
		seedFile(t, dir, name, content)
		if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": name, "_session_id": sess}); res.Error != "" {
			t.Fatalf("%s read failed: %s", name, res.Error)
		}
		res := tool.Execute(map[string]interface{}{
			"path": name, "old_str": oldStr, "new_str": "REPLACED", "_session_id": sess,
		})
		if !strings.Contains(res.Error, "matches") {
			t.Fatalf("%s: expected ambiguity error, got %q", name, res.Error)
		}
		return res.Error
	}

	// 1. Multiline false-positive guard: L1 is "start\nunrelated", ONLY L3 & L5 match "start\ntarget".
	errMsg := runAmbig("multiline.txt", "start\nunrelated\nstart\ntarget\nstart\ntarget\n", "start\ntarget")
	if !strings.Contains(errMsg, "L3") || !strings.Contains(errMsg, "L5") {
		t.Errorf("multiline: missing L3/L5 in %q", errMsg)
	}
	if strings.Contains(errMsg, "L1") {
		t.Errorf("multiline: false-positive L1 in %q", errMsg)
	}

	// 2. Whitespace-normalized rescue ambiguity.
	errMsg = runAmbig("ws.txt", "    foo    bar\n    baz\n    foo   bar\n", "    foo bar")
	if !strings.Contains(errMsg, "L1") || !strings.Contains(errMsg, "L3") {
		t.Errorf("whitespace rescue ambiguity: missing L1/L3 in %q", errMsg)
	}

	// 3. Indent-flexible rescue ambiguity.
	errMsg = runAmbig("indent.txt", "    a()\n    b()\n\n        a()\n        b()\n", "a()\nb()")
	if !strings.Contains(errMsg, "L1") || !strings.Contains(errMsg, "L4") {
		t.Errorf("indent rescue ambiguity: missing L1/L4 in %q", errMsg)
	}

	// 4. Multiple matches on the same line.
	errMsg = runAmbig("sameline.txt", "alpha middle alpha\nbeta\n", "alpha")
	if !strings.Contains(errMsg, "L1:1") || !strings.Contains(errMsg, "L1:14") {
		t.Errorf("same-line ambiguity: expected L1:1 and L1:14 in %q", errMsg)
	}

	// 5. Leading blank line multiline target.
	errMsg = runAmbig("blanklead.txt", "top\n\nfoo\nbar\nmid\n\nfoo\nbar\n", "\nfoo\nbar")
	if !strings.Contains(errMsg, "L2") || !strings.Contains(errMsg, "L6") || !strings.Contains(errMsg, "foo") {
		t.Errorf("leading blank line ambiguity: expected L2, L6, and foo snippet in %q", errMsg)
	}

	// 6. CRLF (\r\n) file ambiguity without leaking \r in hints.
	errMsg = runAmbig("crlf.txt", "one\r\na\r\nb\r\nfour\r\na\r\nb\r\n", "a\r\nb")
	if !strings.Contains(errMsg, "L2") || !strings.Contains(errMsg, "L5") {
		t.Errorf("CRLF ambiguity: expected L2 and L5 in %q", errMsg)
	}
	if strings.Contains(errMsg, "\r") {
		t.Errorf("CRLF ambiguity leaked \\r into error: %q", errMsg)
	}
}

// TestNearestMatchHintLargeFileBounded pins PR #265 Finding 3: a 25k-line file
// with a 500-line failed old_str completes in milliseconds under the strict
// work budget without quadratic blowup.
func TestNearestMatchHintLargeFileBounded(t *testing.T) {
	var fileBuf strings.Builder
	for i := 0; i < 25000; i++ {
		fileBuf.WriteString("func item")
		fileBuf.WriteString(strconv.Itoa(i))
		fileBuf.WriteString("() { return value")
		fileBuf.WriteString(strconv.Itoa(i))
		fileBuf.WriteString(" }\n")
	}
	var oldBuf strings.Builder
	for i := 0; i < 500; i++ {
		oldBuf.WriteString("func missing")
		oldBuf.WriteString(strconv.Itoa(i))
		oldBuf.WriteString("() { return absent")
		oldBuf.WriteString(strconv.Itoa(i))
		oldBuf.WriteString(" }\n")
	}

	dir := t.TempDir()
	seedFile(t, dir, "big.go", fileBuf.String())
	const sess = "big-file-sess"
	ClearReadState(sess)
	t.Cleanup(func() { ClearReadState(sess) })
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "big.go", "_session_id": sess}); res.Error != "" {
		t.Fatalf("read failed: %s", res.Error)
	}
	start := time.Now()
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "big.go", "old_str": oldBuf.String(), "new_str": "// noop", "_session_id": sess,
	})
	elapsed := time.Since(start)
	if !strings.Contains(res.Error, "not found") {
		t.Fatalf("expected not-found error, got: %q", res.Error)
	}
	if elapsed > time.Second {
		t.Fatalf("large-file failed edit took %s, expected bounded sub-second execution", elapsed)
	}
}

// TestEditHintsUTF8SafeAndBudgetStrict pins PR #265 Finding 7: multibyte UTF-8
// runes straddling truncation cutoffs (60, 100, 120, 600) never produce invalid
// UTF-8, CRLF lines strip \r, and nearestMatchHint strictly stays <= 600 bytes.
func TestEditHintsUTF8SafeAndBudgetStrict(t *testing.T) {
	dir := t.TempDir()
	tool := NewEditTool(dir)
	const sess = "utf8-budget-sess"
	ClearReadState(sess)
	t.Cleanup(func() { ClearReadState(sess) })

	// 1. Ambiguity snippet at 60 bytes with 3-byte runes ("日") straddling byte 60.
	line59 := strings.Repeat("a", 59) + "日本語日本語日本語"
	seedFile(t, dir, "u60.txt", line59+"\n"+line59+"\n")
	(&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "u60.txt", "_session_id": sess})
	res := tool.Execute(map[string]interface{}{
		"path": "u60.txt", "old_str": line59, "new_str": "x", "_session_id": sess,
	})
	if !utf8.ValidString(res.Error) {
		t.Errorf("ambiguity error split UTF-8 rune: %q", res.Error)
	}

	// 2. firstLine cutoff at 120 bytes + nearestMatchHint line cutoff at 100 bytes +
	//    600-byte total budget with 4-byte emoji ("🚀") straddling 100/120/600, on CRLF lines.
	var nearBuf strings.Builder
	for i := 0; i < 10; i++ {
		if i == 4 {
			nearBuf.WriteString(strings.Repeat("x ", 49) + "🚀" + " return calculateTotal(items)\r\n")
		} else {
			nearBuf.WriteString(strings.Repeat("z ", 49) + "🚀" + " unrelated padding line\r\n")
		}
	}
	content := nearBuf.String()
	seedFile(t, dir, "u600.txt", content)
	(&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "u600.txt", "_session_id": sess})

	old120 := strings.Repeat("x ", 59) + "🚀" + " return calculateTotal(values)"
	res = tool.Execute(map[string]interface{}{
		"path": "u600.txt", "old_str": old120, "new_str": "z", "_session_id": sess,
	})
	if !utf8.ValidString(res.Error) {
		t.Errorf("not-found error split UTF-8 rune: %q", res.Error)
	}
	if strings.Contains(res.Error, "\r") {
		t.Errorf("not-found error leaked \\r: %q", res.Error)
	}
	if hint := nearestMatchHint(old120, content); hint == "" {
		t.Errorf("expected nearestMatchHint for near-match UTF-8 CRLF line")
	} else {
		if len(hint) > maxNearestMatchHintBytes {
			t.Errorf("nearestMatchHint len = %d > %d: %q", len(hint), maxNearestMatchHintBytes, hint)
		}
		if !utf8.ValidString(hint) {
			t.Errorf("nearestMatchHint invalid UTF-8: %q", hint)
		}
	}
}
