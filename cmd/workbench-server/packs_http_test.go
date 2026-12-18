package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/packs"
)

type packHarness struct {
	t         *testing.T
	srv       *Server
	ts        *httptest.Server
	projectID string
	projPath  string
}

// newPackHarness serves only the packs routes from a private mux (so the tests
// do not depend on server.go wiring). The packs dir is pinned to the server's
// own data dir regardless of the ambient environment.
func newPackHarness(t *testing.T) *packHarness {
	t.Helper()
	t.Setenv(packsDirEnv, "")
	srv, projectID, _ := newTestServerWithThread(t)
	proj, ok := srv.store.GetProject(projectID)
	if !ok {
		t.Fatal("project missing")
	}
	mux := http.NewServeMux()
	srv.registerPacksRoutes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return &packHarness{t: t, srv: srv, ts: ts, projectID: projectID, projPath: proj.Path}
}

func (h *packHarness) raw(method, path, body string) (int, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(method, h.ts.URL+path, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (h *packHarness) do(method, path string, body any) (int, map[string]any) {
	h.t.Helper()
	s := ""
	if body != nil {
		switch v := body.(type) {
		case string:
			s = v
		default:
			b, err := json.Marshal(v)
			if err != nil {
				h.t.Fatal(err)
			}
			s = string(b)
		}
	}
	code, b := h.raw(method, path, s)
	var obj map[string]any
	_ = json.Unmarshal(b, &obj)
	return code, obj
}

func (h *packHarness) userDir() string { return filepath.Join(h.srv.dataDir, "packs") }

func packManifest(id string, extra map[string]any) map[string]any {
	m := map[string]any{
		"schema_version": 1,
		"id":             id,
		"name":           "Test " + id,
		"version":        "1.0.0",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func packIDs(t *testing.T, obj map[string]any) map[string]map[string]any {
	t.Helper()
	list, ok := obj["packs"].([]any)
	if !ok {
		t.Fatalf("packs is not an array: %v", obj["packs"])
	}
	out := map[string]map[string]any{}
	for _, e := range list {
		p := e.(map[string]any)
		id := p["manifest"].(map[string]any)["id"].(string)
		out[id] = p
	}
	return out
}

func writePackFile(t *testing.T, dir, name string, m map[string]any) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPackListIncludesBuiltinsAndEmptyWarnings(t *testing.T) {
	h := newPackHarness(t)
	code, obj := h.do("GET", "/api/v1/packs", nil)
	if code != http.StatusOK {
		t.Fatalf("list: %d %v", code, obj)
	}
	ids := packIDs(t, obj)
	for _, want := range []string{"hirdforge-go-craft", "hirdforge-pr-hygiene"} {
		p, ok := ids[want]
		if !ok {
			t.Fatalf("builtin %s missing: %v", want, ids)
		}
		if p["source"] != "builtin" {
			t.Errorf("%s source = %v", want, p["source"])
		}
	}
	w, ok := obj["warnings"].([]any)
	if !ok || len(w) != 0 {
		t.Errorf("warnings must be a non-null empty array, got %#v", obj["warnings"])
	}
	roots := obj["roots"].(map[string]any)
	if roots["user_dir"] != h.userDir() || roots["project_dir"] != "" {
		t.Errorf("roots = %v", roots)
	}
}

func TestPackListEmptyArraysNotNull(t *testing.T) {
	h := newPackHarness(t)
	_, b := h.raw("GET", "/api/v1/packs", "")
	if strings.Contains(string(b), `"warnings":null`) || strings.Contains(string(b), `"packs":null`) {
		t.Errorf("null leaked into response: %s", b)
	}
}

func TestPackGetAndNotFound(t *testing.T) {
	h := newPackHarness(t)
	code, obj := h.do("GET", "/api/v1/packs/hirdforge-go-craft", nil)
	if code != http.StatusOK {
		t.Fatalf("get: %d %v", code, obj)
	}
	if obj["pack"].(map[string]any)["manifest"].(map[string]any)["id"] != "hirdforge-go-craft" {
		t.Errorf("wrong pack: %v", obj)
	}
	if _, ok := obj["warnings"].([]any); !ok {
		t.Errorf("warnings must be an array: %v", obj["warnings"])
	}
	if code, _ := h.do("GET", "/api/v1/packs/no-such-pack", nil); code != http.StatusNotFound {
		t.Errorf("unknown pack: %d", code)
	}
	if code, _ := h.do("GET", "/api/v1/packs?project_id=p_nope", nil); code != http.StatusNotFound {
		t.Errorf("unknown project on list: %d", code)
	}
	if code, _ := h.do("GET", "/api/v1/projects/p_nope/packs", nil); code != http.StatusNotFound {
		t.Errorf("unknown project on project route: %d", code)
	}
}

func TestPackProjectPrecedenceAndShadowWarning(t *testing.T) {
	h := newPackHarness(t)
	// user shadows builtin
	writePackFile(t, h.userDir(), "hirdforge-go-craft.workbench-pack.json",
		packManifest("hirdforge-go-craft", map[string]any{"name": "User Go Craft"}))
	// project shadows user
	projDir := filepath.Join(h.projPath, ".workbench", "packs")
	writePackFile(t, projDir, "hirdforge-go-craft.workbench-pack.json",
		packManifest("hirdforge-go-craft", map[string]any{"name": "Project Go Craft"}))
	writePackFile(t, projDir, "only-in-project.workbench-pack.json", packManifest("only-in-project", nil))

	// Without a project: the user pack wins, the builtin is shadowed, and the
	// project-only pack is not visible.
	code, obj := h.do("GET", "/api/v1/packs", nil)
	if code != http.StatusOK {
		t.Fatalf("list: %d", code)
	}
	ids := packIDs(t, obj)
	gc := ids["hirdforge-go-craft"]
	if gc["source"] != "user" || gc["manifest"].(map[string]any)["name"] != "User Go Craft" {
		t.Errorf("user must shadow builtin: %v", gc)
	}
	if _, ok := ids["only-in-project"]; ok {
		t.Error("project pack must not appear without project_id")
	}

	code, obj = h.do("GET", "/api/v1/projects/"+h.projectID+"/packs", nil)
	if code != http.StatusOK {
		t.Fatalf("project list: %d %v", code, obj)
	}
	ids = packIDs(t, obj)
	gc = ids["hirdforge-go-craft"]
	if gc["source"] != "project" || gc["manifest"].(map[string]any)["name"] != "Project Go Craft" {
		t.Errorf("project must shadow user: %v", gc)
	}
	if ids["only-in-project"]["source"] != "project" {
		t.Errorf("project-only pack missing: %v", ids)
	}
	if obj["roots"].(map[string]any)["project_dir"] != projDir {
		t.Errorf("roots = %v", obj["roots"])
	}
	shadowed := map[string]bool{}
	for _, w := range obj["warnings"].([]any) {
		wm := w.(map[string]any)
		if wm["kind"] == "shadowed" && wm["pack_id"] == "hirdforge-go-craft" {
			shadowed[wm["source"].(string)] = true
		}
	}
	if !shadowed["user"] || !shadowed["builtin"] {
		t.Errorf("want shadowed warnings for user and builtin, got %v", obj["warnings"])
	}

	// ?project_id= on the plain list route is equivalent.
	code, obj2 := h.do("GET", "/api/v1/packs?project_id="+h.projectID, nil)
	if code != http.StatusOK || packIDs(t, obj2)["only-in-project"] == nil {
		t.Errorf("?project_id list: %d %v", code, obj2)
	}
	code, obj3 := h.do("GET", "/api/v1/packs/only-in-project?project_id="+h.projectID, nil)
	if code != http.StatusOK {
		t.Errorf("get project pack: %d %v", code, obj3)
	}
}

func TestPackBrokenPackWarnsWithoutBreakingOthers(t *testing.T) {
	h := newPackHarness(t)
	if err := os.MkdirAll(h.userDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(h.userDir(), "broken.workbench-pack.json")
	if err := os.WriteFile(bad, []byte(`{"schema_version":1,"id":"broken"`), 0o600); err != nil {
		t.Fatal(err)
	}
	writePackFile(t, h.userDir(), "good-one.workbench-pack.json", packManifest("good-one", nil))

	code, obj := h.do("GET", "/api/v1/packs", nil)
	if code != http.StatusOK {
		t.Fatalf("list: %d", code)
	}
	ids := packIDs(t, obj)
	if ids["good-one"] == nil || ids["hirdforge-pr-hygiene"] == nil {
		t.Errorf("good packs must still load: %v", ids)
	}
	found := false
	for _, w := range obj["warnings"].([]any) {
		wm := w.(map[string]any)
		if wm["kind"] == "invalid" && wm["path"] == bad && wm["message"] != "" {
			found = true
		}
	}
	if !found {
		t.Errorf("want an invalid warning for %s, got %v", bad, obj["warnings"])
	}
}

func TestPackValidate(t *testing.T) {
	h := newPackHarness(t)

	code, obj := h.do("POST", "/api/v1/packs/validate", packManifest("valid-pack", nil))
	if code != http.StatusOK || obj["valid"] != true {
		t.Fatalf("valid manifest: %d %v", code, obj)
	}
	if obj["manifest"].(map[string]any)["id"] != "valid-pack" {
		t.Errorf("manifest echo: %v", obj)
	}

	// Secret-bearing MCP preset.
	secret := packManifest("secret-pack", map[string]any{"mcp_servers": []any{map[string]any{
		"id": "gh", "name": "GitHub", "transport": "stdio", "command": "mcp-gh",
		"args": []string{"--token=ghp" + "_" + "abcdefghijklmnopqrstuvwxyz0123456789"},
	}}})
	code, obj = h.do("POST", "/api/v1/packs/validate", secret)
	if code != http.StatusOK || obj["valid"] != false {
		t.Fatalf("secret manifest must be invalid: %d %v", code, obj)
	}
	if e, _ := obj["error"].(string); !strings.Contains(e, "secret") && !strings.Contains(e, "credential") {
		t.Errorf("error should name the secret problem: %v", obj["error"])
	}

	// Schema violations and malformed JSON.
	bad := packManifest("Bad ID!", nil)
	bad["schema_version"] = 7
	code, obj = h.do("POST", "/api/v1/packs/validate", bad)
	if code != http.StatusOK || obj["valid"] != false || obj["error"] == "" {
		t.Errorf("schema-invalid: %d %v", code, obj)
	}
	code, obj = h.do("POST", "/api/v1/packs/validate", `{not json`)
	if code != http.StatusOK || obj["valid"] != false {
		t.Errorf("malformed: %d %v", code, obj)
	}
	// Unknown fields (e.g. an env map of values) are rejected.
	code, obj = h.do("POST", "/api/v1/packs/validate", `{"schema_version":1,"id":"x-pack","name":"n","version":"1.0.0","env":{"K":"v"}}`)
	if code != http.StatusOK || obj["valid"] != false {
		t.Errorf("unknown field: %d %v", code, obj)
	}
	// validate never writes.
	if _, err := os.Stat(h.userDir()); err == nil {
		t.Error("validate must not create the packs dir")
	}
}

func TestPackBodyTooLarge(t *testing.T) {
	h := newPackHarness(t)
	big := `{"schema_version":1,"id":"big-pack","name":"` + strings.Repeat("a", 1<<20+10) + `"}`
	for _, path := range []string{"/api/v1/packs/validate", "/api/v1/packs/import"} {
		if code, _ := h.raw("POST", path, big); code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s oversized: got %d, want 413", path, code)
		}
	}
	if _, err := os.Stat(h.userDir()); err == nil {
		t.Error("oversized import must not create the packs dir")
	}
}

func TestPackImportPersistsAndConflicts(t *testing.T) {
	h := newPackHarness(t)
	m := packManifest("imported-pack", map[string]any{
		"skills": []any{map[string]any{"name": "Hello", "command": "/hello", "content": "# hi\n"}},
		"themes": []any{map[string]any{"id": "dusk", "inline": map[string]any{"bg": "#000"}}},
	})
	code, obj := h.do("POST", "/api/v1/packs/import", m)
	if code != http.StatusCreated {
		t.Fatalf("import: %d %v", code, obj)
	}
	pack := obj["pack"].(map[string]any)
	if pack["source"] != "user" || pack["manifest"].(map[string]any)["id"] != "imported-pack" {
		t.Errorf("pack = %v", pack)
	}
	target := filepath.Join(h.userDir(), "imported-pack.workbench-pack.json")
	if pack["dir"] != target {
		t.Errorf("dir = %v, want %s", pack["dir"], target)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatalf("not persisted: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %v, want 0600", fi.Mode().Perm())
	}
	var onDisk map[string]any
	raw, _ := os.ReadFile(target)
	if err := json.Unmarshal(raw, &onDisk); err != nil || onDisk["id"] != "imported-pack" {
		t.Errorf("on-disk manifest: %v %s", err, raw)
	}
	// No temp leftovers.
	entries, _ := os.ReadDir(h.userDir())
	if len(entries) != 1 {
		t.Errorf("packs dir should hold exactly the pack file, got %v", entries)
	}

	// Discoverable afterwards.
	_, list := h.do("GET", "/api/v1/packs", nil)
	if packIDs(t, list)["imported-pack"] == nil {
		t.Error("imported pack not listed")
	}

	// Duplicate without overwrite -> 409, file untouched.
	m2 := packManifest("imported-pack", map[string]any{"name": "Replaced", "version": "2.0.0"})
	if code, _ := h.do("POST", "/api/v1/packs/import", m2); code != http.StatusConflict {
		t.Errorf("duplicate: got %d, want 409", code)
	}
	raw2, _ := os.ReadFile(target)
	if string(raw2) != string(raw) {
		t.Error("409 import must not modify the existing file")
	}

	// overwrite=true replaces.
	code, obj = h.do("POST", "/api/v1/packs/import?overwrite=true", m2)
	if code != http.StatusCreated {
		t.Fatalf("overwrite: %d %v", code, obj)
	}
	if obj["pack"].(map[string]any)["manifest"].(map[string]any)["version"] != "2.0.0" {
		t.Errorf("overwrite did not replace: %v", obj)
	}
	entries, _ = os.ReadDir(h.userDir())
	if len(entries) != 1 {
		t.Errorf("overwrite left extra files: %v", entries)
	}
}

func TestPackImportConflictsWithPackDirectory(t *testing.T) {
	h := newPackHarness(t)
	dir := filepath.Join(h.userDir(), "dir-pack")
	writePackFile(t, dir, "workbench-pack.json", packManifest("dir-pack", nil))
	for _, q := range []string{"", "?overwrite=true"} {
		if code, _ := h.do("POST", "/api/v1/packs/import"+q, packManifest("dir-pack", nil)); code != http.StatusConflict {
			t.Errorf("import over directory pack%s: got %d, want 409", q, code)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "workbench-pack.json")); err != nil {
		t.Errorf("directory pack must be untouched: %v", err)
	}
}

func TestPackImportRejectsInvalid(t *testing.T) {
	h := newPackHarness(t)
	cases := map[string]any{
		"file-theme": packManifest("file-theme", map[string]any{"themes": []any{map[string]any{"id": "t", "file": "t.json"}}}),
		"file-skill": packManifest("file-skill", map[string]any{"skills": []any{map[string]any{"name": "S", "command": "/s", "file": "s.md"}}}),
		"secret-mcp": packManifest("secret-mcp", map[string]any{"mcp_servers": []any{map[string]any{
			"id": "m", "name": "M", "transport": "stdio", "command": "srv",
			"args": []string{"--api-" + "key=sk" + "-" + "abcdefghijklmnopqrstuvwx"},
		}}}),
		"bad-schema": map[string]any{"schema_version": 2, "id": "bad-schema", "name": "n", "version": "1.0.0"},
		"bad-id":     packManifest("../evil", nil),
	}
	for name, body := range cases {
		code, obj := h.do("POST", "/api/v1/packs/import", body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%v)", name, code, obj)
		}
	}
	if code, _ := h.do("POST", "/api/v1/packs/import", `{nope`); code != http.StatusBadRequest {
		t.Errorf("malformed JSON: got %d, want 400", code)
	}
	// Absence of side effect: nothing was written anywhere.
	if entries, err := os.ReadDir(h.userDir()); err == nil && len(entries) != 0 {
		t.Errorf("rejected imports must not write files, found %v", entries)
	}
	if _, err := os.Stat(filepath.Join(h.srv.dataDir, "evil.workbench-pack.json")); err == nil {
		t.Error("path traversal id wrote outside the packs dir")
	}
}

func TestPackImportHonoursPacksDirEnv(t *testing.T) {
	h := newPackHarness(t)
	custom := filepath.Join(t.TempDir(), "custom-packs")
	t.Setenv(packsDirEnv, custom)
	if code, obj := h.do("POST", "/api/v1/packs/import", packManifest("env-pack", nil)); code != http.StatusCreated {
		t.Fatalf("import: %d %v", code, obj)
	}
	if _, err := os.Stat(filepath.Join(custom, "env-pack.workbench-pack.json")); err != nil {
		t.Errorf("env dir not used: %v", err)
	}
	if _, err := os.Stat(h.userDir()); err == nil {
		t.Error("default dir must not be created when the env override is set")
	}
}

func TestPackDelete(t *testing.T) {
	h := newPackHarness(t)
	if code, obj := h.do("POST", "/api/v1/packs/import", packManifest("to-delete", nil)); code != http.StatusCreated {
		t.Fatalf("import: %d %v", code, obj)
	}
	code, obj := h.do("DELETE", "/api/v1/packs/to-delete", nil)
	if code != http.StatusOK || obj["deleted"] != true || obj["id"] != "to-delete" {
		t.Fatalf("delete: %d %v", code, obj)
	}
	if _, err := os.Stat(filepath.Join(h.userDir(), "to-delete.workbench-pack.json")); err == nil {
		t.Error("file still present after delete")
	}
	if code, _ := h.do("DELETE", "/api/v1/packs/to-delete", nil); code != http.StatusNotFound {
		t.Errorf("second delete: %d, want 404", code)
	}

	// Directory pack.
	dir := filepath.Join(h.userDir(), "dir-pack")
	writePackFile(t, dir, "workbench-pack.json", packManifest("dir-pack", nil))
	if code, obj := h.do("DELETE", "/api/v1/packs/dir-pack", nil); code != http.StatusOK {
		t.Fatalf("delete dir pack: %d %v", code, obj)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("pack directory still present")
	}
}

func TestPackDeleteRefusesBuiltin(t *testing.T) {
	h := newPackHarness(t)
	code, obj := h.do("DELETE", "/api/v1/packs/hirdforge-go-craft", nil)
	if code != http.StatusForbidden {
		t.Fatalf("builtin delete: %d %v", code, obj)
	}
	if e, _ := obj["error"].(string); !strings.Contains(e, "built-in packs cannot be deleted") {
		t.Errorf("message = %v", obj["error"])
	}
	if code, _ := h.do("GET", "/api/v1/packs/hirdforge-go-craft", nil); code != http.StatusOK {
		t.Errorf("builtin must still be listed: %d", code)
	}
}

func TestPackDeleteRejectsTraversalAndUnknown(t *testing.T) {
	h := newPackHarness(t)
	// A victim file next to the packs dir that traversal would reach.
	victim := filepath.Join(h.srv.dataDir, "victim.workbench-pack.json")
	if err := os.WriteFile(victim, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"..", "..%2Fvictim", "a%2Fb", "UPPER", "x", ".hidden", "a..b/../c", "%2e%2e"} {
		code, _ := h.do("DELETE", "/api/v1/packs/"+id, nil)
		if code != http.StatusBadRequest && code != http.StatusNotFound && code != http.StatusMovedPermanently {
			t.Errorf("DELETE %q: got %d, want 400/404", id, code)
		}
	}
	if code, _ := h.do("DELETE", "/api/v1/packs/a..b", nil); code != http.StatusBadRequest {
		// "a..b" does not match the slug rule? (dots are not allowed) -> 400.
		t.Errorf("DELETE a..b: got %d, want 400", code)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("traversal deleted a file outside the packs dir: %v", err)
	}
	if code, _ := h.do("DELETE", "/api/v1/packs/not-installed", nil); code != http.StatusNotFound {
		t.Errorf("unknown: %d, want 404", code)
	}
}

func TestPackDeleteNeverFollowsSymlinkOutOfUserDir(t *testing.T) {
	h := newPackHarness(t)
	outside := t.TempDir()
	keep := writePackFile(t, outside, "workbench-pack.json", packManifest("linked-pack", nil))
	if err := os.MkdirAll(h.userDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(h.userDir(), "linked-pack")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	outFile := filepath.Join(outside, "target.workbench-pack.json")
	if err := os.WriteFile(outFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outFile, filepath.Join(h.userDir(), "linked-file.workbench-pack.json")); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"linked-pack", "linked-file"} {
		if code, obj := h.do("DELETE", "/api/v1/packs/"+id, nil); code != http.StatusOK {
			t.Fatalf("delete %s: %d %v", id, code, obj)
		}
	}
	// The links are gone, the targets are not.
	if _, err := os.Lstat(filepath.Join(h.userDir(), "linked-pack")); err == nil {
		t.Error("dir symlink should have been removed")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("symlink target contents were deleted: %v", err)
	}
	if _, err := os.Stat(outFile); err != nil {
		t.Errorf("symlinked file target was deleted: %v", err)
	}
}

func TestPackInstallAutomationCreatesRule(t *testing.T) {
	h := newPackHarness(t)
	path := "/api/v1/packs/hirdforge-pr-hygiene/install-automation"

	// Default: disabled.
	code, obj := h.do("POST", path, map[string]any{"automation_id": "pr-check-failed-triage", "project_id": h.projectID})
	if code != http.StatusCreated {
		t.Fatalf("install: %d %v", code, obj)
	}
	rule := obj["rule"].(map[string]any)
	if rule["enabled"] != false {
		t.Errorf("rule must default to disabled: %v", rule)
	}
	if rule["trigger_event"] != "pr.check_failed" || rule["action_kind"] != "enqueue_message" ||
		rule["project_id"] != h.projectID || rule["name"] != "Triage failed PR checks" ||
		rule["cooldown_seconds"] != float64(300) || rule["max_fires_per_hour"] != float64(6) {
		t.Errorf("rule fields: %v", rule)
	}
	stored, err := h.srv.store.ListAutomationRules(h.projectID)
	if err != nil || len(stored) != 1 {
		t.Fatalf("persisted rules = %v, err %v", stored, err)
	}
	if stored[0].ID != rule["id"] || stored[0].Enabled {
		t.Errorf("stored = %+v", stored[0])
	}
	if !strings.Contains(string(stored[0].ActionConfig), "propose a minimal fix") {
		t.Errorf("action_config not carried over: %s", stored[0].ActionConfig)
	}

	// Explicitly enabled.
	code, obj = h.do("POST", path, map[string]any{"automation_id": "pr-check-failed-triage", "enabled": true})
	if code != http.StatusCreated || obj["rule"].(map[string]any)["enabled"] != true {
		t.Fatalf("enabled install: %d %v", code, obj)
	}
	all, _ := h.srv.store.ListAutomationRules("")
	if len(all) != 2 {
		t.Errorf("want 2 rules, got %d", len(all))
	}
}

func TestPackInstallAutomationErrors(t *testing.T) {
	h := newPackHarness(t)
	before, _ := h.srv.store.ListAutomationRules("")

	cases := []struct {
		name, path string
		body       any
		want       int
	}{
		{"unknown pack", "/api/v1/packs/no-such-pack/install-automation", map[string]any{"automation_id": "x"}, 404},
		{"unknown preset", "/api/v1/packs/hirdforge-pr-hygiene/install-automation", map[string]any{"automation_id": "nope"}, 404},
		{"pack without automations", "/api/v1/packs/hirdforge-go-craft/install-automation", map[string]any{"automation_id": "x"}, 404},
		{"missing automation_id", "/api/v1/packs/hirdforge-pr-hygiene/install-automation", map[string]any{}, 400},
		{"unknown field", "/api/v1/packs/hirdforge-pr-hygiene/install-automation", map[string]any{"automation_id": "pr-check-failed-triage", "bogus": 1}, 400},
		{"malformed body", "/api/v1/packs/hirdforge-pr-hygiene/install-automation", `{`, 400},
		{"unknown project", "/api/v1/packs/hirdforge-pr-hygiene/install-automation", map[string]any{"automation_id": "pr-check-failed-triage", "project_id": "p_nope"}, 404},
	}
	for _, c := range cases {
		if code, obj := h.do("POST", c.path, c.body); code != c.want {
			t.Errorf("%s: got %d, want %d (%v)", c.name, code, c.want, obj)
		}
	}

	// A preset the engine rejects (but the manifest schema accepts) is a 400
	// and creates nothing. (An unknown trigger_event is already refused at
	// import time -- see TestPackImportRejectsUnknownTriggerAndAction.)
	bad := packManifest("bad-preset", map[string]any{"automations": []any{map[string]any{
		"id": "bad", "name": "Bad", "trigger_event": "turn.ended", "action_kind": "enqueue_message",
		"action_config": map[string]any{"prompt": "  "},
	}}})
	if code, obj := h.do("POST", "/api/v1/packs/import", bad); code != http.StatusCreated {
		t.Fatalf("import bad-preset: %d %v", code, obj)
	}
	if code, obj := h.do("POST", "/api/v1/packs/bad-preset/install-automation", map[string]any{"automation_id": "bad"}); code != http.StatusBadRequest {
		t.Errorf("engine-invalid preset: got %d, want 400 (%v)", code, obj)
	}
	after, _ := h.srv.store.ListAutomationRules("")
	if len(after) != len(before) {
		t.Errorf("failed installs must not create rules: %d -> %d", len(before), len(after))
	}
}

// ---- Opus audit regression tests (P1-1, P1-3, P2-1/2/3/6/7/13) ----

func TestPackUserPackIsIdentifiedByManifestIDNotDirName(t *testing.T) {
	h := newPackHarness(t)
	dir := filepath.Join(h.userDir(), "foo")
	writePackFile(t, dir, "workbench-pack.json", packManifest("bar", nil))

	// "foo" is only a directory name; no pack has that ID.
	if code, obj := h.do("DELETE", "/api/v1/packs/foo", nil); code != http.StatusNotFound {
		t.Fatalf("DELETE by dir name: got %d, want 404 (%v)", code, obj)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("pack %q must not be deleted via its directory name: %v", "bar", err)
	}
	// Importing the same ID is a conflict even though the file name differs,
	// with or without overwrite (a directory pack is never replaced).
	for _, q := range []string{"", "?overwrite=true"} {
		if code, obj := h.do("POST", "/api/v1/packs/import"+q, packManifest("bar", nil)); code != http.StatusConflict {
			t.Errorf("import bar%s over foo/: got %d, want 409 (%v)", q, code, obj)
		}
	}
	if _, err := os.Stat(filepath.Join(h.userDir(), "bar.workbench-pack.json")); err == nil {
		t.Error("a duplicate bar.workbench-pack.json must not have been written")
	}
	// Deleting by the real ID removes it.
	if code, obj := h.do("DELETE", "/api/v1/packs/bar", nil); code != http.StatusOK {
		t.Fatalf("DELETE bar: %d %v", code, obj)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("pack directory still present after DELETE by manifest ID")
	}
}

func TestPackImportOverwriteReplacesSameIDFileUnderOtherName(t *testing.T) {
	h := newPackHarness(t)
	old := writePackFile(t, h.userDir(), "legacy-name.workbench-pack.json", packManifest("bar", map[string]any{"version": "1.0.0"}))

	if code, _ := h.do("POST", "/api/v1/packs/import", packManifest("bar", nil)); code != http.StatusConflict {
		t.Fatalf("import without overwrite: want 409, got %d", code)
	}
	code, obj := h.do("POST", "/api/v1/packs/import?overwrite=true", packManifest("bar", map[string]any{"version": "2.0.0"}))
	if code != http.StatusCreated {
		t.Fatalf("overwrite: %d %v", code, obj)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("the superseded same-ID file must be removed, not left as a shadowed twin")
	}
	if _, err := os.Stat(filepath.Join(h.userDir(), "bar.workbench-pack.json")); err != nil {
		t.Errorf("new pack missing: %v", err)
	}
	_, list := h.do("GET", "/api/v1/packs", nil)
	if w, _ := list["warnings"].([]any); len(w) != 0 {
		t.Errorf("no shadow/duplicate warnings expected: %v", w)
	}
	if v := packIDs(t, list)["bar"]["manifest"].(map[string]any)["version"]; v != "2.0.0" {
		t.Errorf("listed version = %v", v)
	}
}

func TestPackDeleteNeverRemovesADifferentPackNamedLikeTheID(t *testing.T) {
	h := newPackHarness(t)
	// File name says "bar", manifest says "baz".
	f := writePackFile(t, h.userDir(), "bar.workbench-pack.json", packManifest("baz", nil))
	if code, obj := h.do("DELETE", "/api/v1/packs/bar", nil); code != http.StatusNotFound {
		t.Fatalf("DELETE bar: got %d, want 404 (%v)", code, obj)
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatalf("pack baz was deleted via a filename match: %v", err)
	}
	// Importing "bar" must not clobber the file that holds baz.
	for _, q := range []string{"", "?overwrite=true"} {
		if code, obj := h.do("POST", "/api/v1/packs/import"+q, packManifest("bar", nil)); code != http.StatusConflict {
			t.Errorf("import bar%s onto baz's file: got %d, want 409 (%v)", q, code, obj)
		}
	}
	b, _ := os.ReadFile(f)
	if !strings.Contains(string(b), `"baz"`) {
		t.Errorf("baz's file was modified: %s", b)
	}
	if code, obj := h.do("DELETE", "/api/v1/packs/baz", nil); code != http.StatusOK {
		t.Fatalf("DELETE baz: %d %v", code, obj)
	}
	if _, err := os.Stat(f); err == nil {
		t.Error("baz's file should be gone")
	}
}

func TestPackDeleteBrokenPackByEntryName(t *testing.T) {
	h := newPackHarness(t)
	if err := os.MkdirAll(h.userDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(h.userDir(), "broken-one.workbench-pack.json")
	if err := os.WriteFile(f, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, obj := h.do("DELETE", "/api/v1/packs/broken-one", nil); code != http.StatusOK {
		t.Fatalf("DELETE broken pack: %d %v", code, obj)
	}
	if _, err := os.Stat(f); err == nil {
		t.Error("broken pack file should be removed")
	}
}

func TestPackConcurrentImportsOfSameIDExactlyOneWins(t *testing.T) {
	h := newPackHarness(t)
	const n = 12
	body, _ := json.Marshal(packManifest("race-pack", nil))
	codes := make([]int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			codes[i], _ = h.raw("POST", "/api/v1/packs/import", string(body))
		}(i)
	}
	close(start)
	wg.Wait()
	created, conflict := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflict++
		}
	}
	if created != 1 || conflict != n-1 {
		t.Fatalf("codes = %v: want exactly one 201 and %d x 409", codes, n-1)
	}
	entries, _ := os.ReadDir(h.userDir())
	if len(entries) != 1 {
		t.Errorf("exactly the pack file expected (no temp leftovers): %v", entries)
	}
}

// compactManifestBytes builds a compact, un-indented, un-HTML-escaped manifest
// of about total bytes using inline skills full of <, > and &.
func compactManifestBytes(t *testing.T, id string, total int) []byte {
	t.Helper()
	const nSkills = 5
	per := total/nSkills - 1000 // each skill stays under MaxAssetBytes; padded up below
	var skills []packs.SkillEntry
	for i := 0; i < nSkills; i++ {
		skills = append(skills, packs.SkillEntry{Name: fmt.Sprintf("s%d", i), Command: fmt.Sprintf("/s%d", i),
			Content: strings.Repeat("<&>", per/3)})
	}
	m := packs.Manifest{SchemaVersion: 1, ID: id, Name: "Big", Version: "1.0.0", Skills: skills}
	enc := func() []byte {
		var buf bytes.Buffer
		e := json.NewEncoder(&buf)
		e.SetEscapeHTML(false)
		if err := e.Encode(m); err != nil {
			t.Fatal(err)
		}
		return bytes.TrimSpace(buf.Bytes())
	}
	b := enc()
	// Grow the last skill so the whole document lands just under the limit.
	if pad := total - len(b); pad > 0 {
		m.Skills[nSkills-1].Content += strings.Repeat("a", pad)
		b = enc()
	}
	return b
}

func TestPackImportAcceptsWhateverValidateAccepts(t *testing.T) {
	h := newPackHarness(t)
	body := compactManifestBytes(t, "near-limit", packs.MaxManifestBytes-16)
	if len(body) >= packs.MaxManifestBytes || len(body) < packs.MaxManifestBytes-64 {
		t.Fatalf("test body size %d not just under %d", len(body), packs.MaxManifestBytes)
	}
	code, v := h.do("POST", "/api/v1/packs/validate", string(body))
	if code != http.StatusOK || v["valid"] != true {
		t.Fatalf("validate: %d %v", code, v["error"])
	}
	code, obj := h.do("POST", "/api/v1/packs/import", string(body))
	if code != http.StatusCreated {
		t.Fatalf("import of a manifest that validated: %d %v", code, obj["error"])
	}
	onDisk, err := os.ReadFile(filepath.Join(h.userDir(), "near-limit.workbench-pack.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(onDisk, body) || len(onDisk) > packs.MaxManifestBytes {
		t.Errorf("stored bytes must be the validated bytes (no re-indent / HTML-escape): %d vs %d", len(onDisk), len(body))
	}
	if bytes.Contains(onDisk, []byte(`\u003c`)) {
		t.Error("stored manifest was HTML-escaped")
	}
	if _, list := h.do("GET", "/api/v1/packs", nil); packIDs(t, list)["near-limit"] == nil {
		t.Error("imported near-limit pack must load and be listed")
	}
}

func TestPackImportRejectsUnknownTriggerAndAction(t *testing.T) {
	h := newPackHarness(t)
	for name, preset := range map[string]map[string]any{
		"trigger": {"id": "a", "name": "A", "trigger_event": "session.ended", "action_kind": "enqueue_message", "action_config": map[string]any{"prompt": "x"}},
		"action":  {"id": "a", "name": "A", "trigger_event": "turn.ended", "action_kind": "rm_rf"},
	} {
		code, obj := h.do("POST", "/api/v1/packs/import", packManifest("bad-"+name, map[string]any{"automations": []any{preset}}))
		if code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%v)", name, code, obj)
		}
	}
	// And the secret-bearing shapes are refused at import time too.
	for name, preset := range map[string]map[string]any{
		"secret-in-config": {"id": "a", "name": "A", "trigger_event": "turn.ended", "action_kind": "enqueue_message",
			"action_config": map[string]any{"prompt": "use ghp" + "_" + "abcdefghijklmnopqrstuvwxyz0123"}},
		"url-secret-query": {"id": "a", "name": "A", "trigger_event": "turn.ended", "action_kind": "webhook_notify",
			"action_config": map[string]any{"url": "https://hooks.example.com/x?token=abc123"}},
	} {
		code, obj := h.do("POST", "/api/v1/packs/import", packManifest("bad-"+name, map[string]any{"automations": []any{preset}}))
		if code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400 (%v)", name, code, obj)
		}
	}
	if entries, _ := os.ReadDir(h.userDir()); len(entries) != 0 {
		t.Errorf("rejected imports must write nothing: %v", entries)
	}
}

func TestPackInstallAutomationRejectsWebhookSecretRef(t *testing.T) {
	h := newPackHarness(t)
	m := packManifest("hook-pack", map[string]any{"automations": []any{map[string]any{
		"id": "notify", "name": "Notify", "trigger_event": "loop.completed", "action_kind": "webhook_notify",
		"action_config": map[string]any{"url": "https://hooks.example.com/x", "secret_ref": "MY_SECRET"},
	}}})
	if code, obj := h.do("POST", "/api/v1/packs/import", m); code != http.StatusCreated {
		t.Fatalf("import: %d %v", code, obj)
	}
	before, _ := h.srv.store.ListAutomationRules("")
	code, obj := h.do("POST", "/api/v1/packs/hook-pack/install-automation", map[string]any{"automation_id": "notify"})
	if code != http.StatusBadRequest {
		t.Fatalf("webhook preset with secret_ref: got %d, want 400 (%v)", code, obj)
	}
	after, _ := h.srv.store.ListAutomationRules("")
	if len(after) != len(before) {
		t.Error("a rejected preset must not create a rule")
	}
}

func TestPackInstallAutomationReportsProvenanceAndBoundsBody(t *testing.T) {
	h := newPackHarness(t)
	code, obj := h.do("POST", "/api/v1/packs/hirdforge-pr-hygiene/install-automation", map[string]any{"automation_id": "pr-check-failed-triage"})
	if code != http.StatusCreated || obj["pack_source"] != "builtin" {
		t.Fatalf("builtin install: %d %v", code, obj)
	}
	m := packManifest("user-auto", map[string]any{"automations": []any{map[string]any{
		"id": "triage", "name": "Triage", "trigger_event": "pr.check_failed", "action_kind": "enqueue_message",
		"action_config": map[string]any{"prompt": "look"},
	}}})
	if code, obj := h.do("POST", "/api/v1/packs/import", m); code != http.StatusCreated {
		t.Fatalf("import: %d %v", code, obj)
	}
	code, obj = h.do("POST", "/api/v1/packs/user-auto/install-automation", map[string]any{"automation_id": "triage"})
	if code != http.StatusCreated || obj["pack_source"] != "user" {
		t.Fatalf("user install: %d %v", code, obj)
	}

	big := `{"automation_id":"` + strings.Repeat("a", 70<<10) + `"}`
	if code, _ := h.raw("POST", "/api/v1/packs/user-auto/install-automation", big); code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: got %d, want 413", code)
	}
}

func TestPackDiscoveryRejectsSymlinkEscapeViaAPI(t *testing.T) {
	h := newPackHarness(t)
	outside := t.TempDir()
	writePackFile(t, outside, "evil.json", packManifest("evil-pack", nil))
	if err := os.MkdirAll(h.userDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "evil.json"), filepath.Join(h.userDir(), "evil.workbench-pack.json")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	code, list := h.do("GET", "/api/v1/packs", nil)
	if code != http.StatusOK || packIDs(t, list)["evil-pack"] != nil {
		t.Fatalf("a symlink escaping the packs dir must not load: %d", code)
	}
	warns, _ := list["warnings"].([]any)
	found := false
	for _, w := range warns {
		if strings.Contains(fmt.Sprint(w), "outside") {
			found = true
		}
	}
	if !found {
		t.Errorf("escape must be reported loudly: %v", warns)
	}
}
