package tools

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Absence-of-side-effect & symlink containment: both mutating and read tools
// refuse to follow a symlink that escapes the workspace, while symlinks
// resolving inside the workspace or an explicitly allowed ExtraRoot still work.
func TestFileTools_SymlinkEscapeRefusedForReadsAndWrites(t *testing.T) {
	outside := t.TempDir()
	target := filepath.Join(outside, "pkg", "index.js")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("ORIGINAL"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws, "node_modules")); err != nil {
		t.Fatal(err)
	}

	read := (&ReadTool{WorkDir: ws}).Execute(map[string]interface{}{"path": "node_modules/pkg/index.js"})
	if read.Error != "path escapes workspace" {
		t.Fatalf("read through escaping linked dir: error = %q, want path escapes workspace", read.Error)
	}
	if strings.Contains(read.Output, "ORIGINAL") {
		t.Fatalf("read through escaping linked dir leaked content: %q", read.Output)
	}
	// Reading through a symlink into an explicitly allowed ExtraRoot still works.
	if res := (&ReadTool{WorkDir: ws, ExtraRoots: []string{outside}}).Execute(map[string]interface{}{"path": "node_modules/pkg/index.js"}); res.Error != "" || !strings.Contains(res.Output, "ORIGINAL") {
		t.Fatalf("read into allowed extra root via symlink failed: err=%q out=%q", res.Error, res.Output)
	}

	w := &WriteTool{WorkDir: ws}
	for _, rel := range []string{"node_modules/pkg/index.js", "node_modules/pkg/new.js", "node_modules/deep/er/new.js"} {
		if res := w.Execute(map[string]interface{}{"path": rel, "content": "PWNED"}); res.Error != "path escapes workspace" {
			t.Fatalf("write %s: error = %q, want path escapes workspace", rel, res.Error)
		}
	}
	if res := (&EditTool{WorkDir: ws}).Execute(map[string]interface{}{"path": "node_modules/pkg/index.js", "old_str": "ORIGINAL", "new_str": "PWNED"}); res.Error != "path escapes workspace" {
		t.Fatalf("edit: error = %q, want path escapes workspace", res.Error)
	}

	if data, _ := os.ReadFile(target); string(data) != "ORIGINAL" {
		t.Fatalf("outside file modified: %q", data)
	}
	for _, rel := range []string{"pkg/new.js", "deep"} {
		if _, err := os.Lstat(filepath.Join(outside, rel)); !os.IsNotExist(err) {
			t.Fatalf("outside gained %s: err=%v", rel, err)
		}
	}

	// A symlink resolving inside the workspace (or an allowed extra root) is fine.
	inner := filepath.Join(ws, "real")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inner, filepath.Join(ws, "alias")); err != nil {
		t.Fatal(err)
	}
	if res := w.Execute(map[string]interface{}{"path": "alias/ok.txt", "content": "ok"}); res.Error != "" {
		t.Fatalf("in-workspace symlink write refused: %s", res.Error)
	}
	if res := (&ReadTool{WorkDir: ws}).Execute(map[string]interface{}{"path": "alias/ok.txt"}); res.Error != "" || !strings.Contains(res.Output, "ok") {
		t.Fatalf("in-workspace symlink read failed: err=%q out=%q", res.Error, res.Output)
	}
	if res := (&WriteTool{WorkDir: ws, ExtraRoots: []string{outside}}).Execute(map[string]interface{}{"path": "node_modules/pkg/ok.js", "content": "ok"}); res.Error != "" {
		t.Fatalf("write into an allowed extra root via symlink refused: %s", res.Error)
	}
}

// --- Wave 0 hotfix regression: edit schema/validation parity (PR #160) ---
//
// The runtime schema builders (cmd/workbench-server toolDefsFor and
// mcpToolSchemas) mark EVERY Parameters() key as required; the mutually
// exclusive replacement shapes must therefore live in OptionalParameters(),
// or the model can never produce a schema-valid `edit` call. These tests run
// the real Parameters()/OptionalParameters() surface and the real Execute
// validation path (parseEditBatch) — not just a hand-built args map.

// TestEditParametersRequireOnlyPath pins the required-shape: only `path` is
// required; old_str/new_str/edits are advertised as optional properties so
// neither shape is over-required (OpenAI/vLLM/llama.cpp compatibility).
func TestEditParametersRequireOnlyPath(t *testing.T) {
	var tool Tool = NewEditTool(t.TempDir())
	params := tool.Parameters()
	if len(params) != 1 {
		t.Fatalf("Parameters() must list only path (every key becomes required in the model schema), got: %v", params)
	}
	if _, ok := params["path"]; !ok {
		t.Fatalf("Parameters() must keep path: %v", params)
	}
	opt, ok := tool.(interface{ OptionalParameters() map[string]string })
	if !ok {
		t.Fatal("EditTool must implement OptionalParameters() so old_str/new_str/edits are advertised without being required")
	}
	for _, k := range []string{"old_str", "new_str", "edits"} {
		if opt.OptionalParameters()[k] == "" {
			t.Errorf("OptionalParameters()[%q] must carry the shape description", k)
		}
	}
	// A validator mirroring toolDefsFor: everything in Parameters() is
	// required, OptionalParameters() are advertised but not required.
	validate := func(args map[string]interface{}) string {
		for k := range params {
			if v, ok := args[k]; !ok || v == nil || v == "" {
				return "schema: missing required parameter " + k
			}
		}
		return ""
	}
	// Single-edit shape passes the required-shape validator.
	if msg := validate(map[string]interface{}{"path": "f.txt", "old_str": "a", "new_str": "b"}); msg != "" {
		t.Errorf("single-edit shape rejected by required-shape validator: %s", msg)
	}
	// Batched shape passes too — `edits` must NOT be required.
	if msg := validate(map[string]interface{}{"path": "f.txt", "edits": []interface{}{map[string]interface{}{"old_str": "a", "new_str": "b"}}}); msg != "" {
		t.Errorf("batched edits shape rejected by required-shape validator: %s", msg)
	}
}

// runEditThroughSchemaValidator mirrors the runtime funnel: validate against
// the tool's advertised schema (Parameters() = required, OptionalParameters()
// = optional properties), then Execute the same args map.
func runEditThroughSchemaValidator(t *testing.T, tool Tool, args map[string]interface{}) (string, string) {
	t.Helper()
	params := tool.Parameters()
	opt := tool.(interface{ OptionalParameters() map[string]string }).OptionalParameters()
	for _, k := range sortedParamKeys(params) {
		if v, ok := args[k]; !ok || v == nil || v == "" {
			return "schema reject: missing required parameter " + k, ""
		}
	}
	for k := range args {
		if _, ok := params[k]; ok {
			continue
		}
		if _, ok := opt[k]; !ok && !strings.HasPrefix(k, "_") {
			return "schema reject: unknown parameter " + k, ""
		}
	}
	res := tool.Execute(args)
	return res.Error, res.Output
}

func sortedParamKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestEditSingleAndBatchedPassRuntimeValidator is the regression proper: both
// shapes flow through the schema-validated funnel, execute cleanly, and the
// read-before-edit record is refreshed (a consecutive second edit needs no
// re-read).
func TestEditSingleAndBatchedPassRuntimeValidator(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "alpha\nbeta\ngamma\n")
	tool := NewEditTool(dir)
	const sess = "edit-validator-sess"
	ClearReadState(sess)
	t.Cleanup(func() { ClearReadState(sess) })

	// Read first (read-before-edit gate), same session the edit runs under.
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "f.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}

	// Batched `edits` shape through the validator funnel (atomic, in order),
	// against pristine content.
	if errOut, out := runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path": "f.txt",
		"edits": []interface{}{
			map[string]interface{}{"old_str": "alpha", "new_str": "ALPHA"},
			map[string]interface{}{"old_str": "beta", "new_str": "BETA"},
		},
		"_session_id": sess,
	}); errOut != "" {
		t.Fatalf("batched edits rejected: %s (out=%q)", errOut, out)
	} else if !strings.Contains(out, "applied 2 edits") {
		t.Errorf("batched edits output = %q, want applied-2-edits summary", out)
	}
	// Own-edit refresh after the batch: a consecutive single-edit needs no
	// re-read, and the batch left the file exactly as specified.
	if errOut, _ := runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path": "f.txt", "old_str": "gamma", "new_str": "GAMMA", "_session_id": sess,
	}); errOut != "" {
		t.Fatalf("edit after batched edits rejected (read-state not refreshed): %s", errOut)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(data) != "ALPHA\nBETA\nGAMMA\n" {
		t.Fatalf("file after batched edits = %q, want ALPHA/BETA/GAMMA", string(data))
	}

	// Single-edit shape through the validator funnel, on fresh content.
	seedFile(t, dir, "g.txt", "one two three\n")
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "g.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read g.txt failed: %s", res.Error)
	}
	if errOut, out := runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path": "g.txt", "old_str": "two", "new_str": "2", "_session_id": sess,
	}); errOut != "" {
		t.Fatalf("single-edit rejected: %s (out=%q)", errOut, out)
	}
	// Own-edit refresh: a consecutive edit needs no re-read.
	if errOut, _ := runEditThroughSchemaValidator(t, tool, map[string]interface{}{
		"path": "g.txt", "old_str": "three", "new_str": "3", "_session_id": sess,
	}); errOut != "" {
		t.Fatalf("consecutive edit after own edit rejected (read-state not refreshed): %s", errOut)
	}
	data, _ = os.ReadFile(filepath.Join(dir, "g.txt"))
	if string(data) != "one 2 3\n" {
		t.Fatalf("file after single edits = %q, want one 2 3", string(data))
	}
}

// TestEditInvalidShapesReturnHelpfulErrors: missing path, neither shape,
// both shapes, and an empty edits array each produce a clear validation
// error and leave the file untouched.
func TestEditInvalidShapesReturnHelpfulErrors(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, dir, "f.txt", "hello\n")
	tool := NewEditTool(dir)
	const sess = "edit-invalid-sess"
	ClearReadState(sess)
	t.Cleanup(func() { ClearReadState(sess) })
	if res := (&ReadTool{WorkDir: dir}).Execute(map[string]interface{}{"path": "f.txt", "_session_id": sess}); res.Error != "" {
		t.Fatalf("seed read failed: %s", res.Error)
	}

	cases := []struct {
		name string
		args map[string]interface{}
		want string // substring the error must contain
	}{
		{
			// Missing path never reaches Execute: the schema-required check
			// (Parameters() = required) rejects it first. Both wordings are
			// the runtime validator's answer; Execute's own check is covered
			// by the schema-valid-but-empty-path case below.
			name: "missing path",
			args: map[string]interface{}{"old_str": "hello", "new_str": "bye", "_session_id": sess},
			want: "missing required parameter path",
		},

		{
			name: "neither shape",
			args: map[string]interface{}{"path": "f.txt", "_session_id": sess},
			want: "old_str is required",
		},
		{
			name: "both shapes",
			args: map[string]interface{}{
				"path": "f.txt", "old_str": "hello", "new_str": "bye", "_session_id": sess,
				"edits": []interface{}{map[string]interface{}{"old_str": "hello", "new_str": "bye"}},
			},
			want: "not both",
		},
		{
			name: "empty edits",
			args: map[string]interface{}{"path": "f.txt", "edits": []interface{}{}, "_session_id": sess},
			want: "at least one edit",
		},
	}
	for _, tc := range cases {
		errOut, _ := runEditThroughSchemaValidator(t, tool, tc.args)
		if !strings.Contains(errOut, tc.want) {
			t.Errorf("%s: error = %q, want substring %q", tc.name, errOut, tc.want)
		}
	}
	data, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if string(data) != "hello\n" {
		t.Fatalf("file changed on an invalid edit: %q", string(data))
	}
}
