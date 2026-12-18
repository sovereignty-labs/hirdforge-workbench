package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agentpolicy "github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// skillHarness is a test server plus a mux of the Tomte routes (which now
// carry the tomte-skills endpoints), mirroring newTomteHarness.
type skillHarness struct {
	*testServer
	api *httptest.Server
}

func newSkillHarness(t *testing.T) *skillHarness {
	t.Helper()
	h := newTestServerWith(t, nil)
	mux := http.NewServeMux()
	h.srv.registerTomteRoutes(mux)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	return &skillHarness{testServer: h, api: api}
}

func (h *skillHarness) call(method, path string, body any) (int, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.api.URL+path, rdr)
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := h.api.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (h *skillHarness) obj(method, path string, body any) (int, map[string]any) {
	h.t.Helper()
	code, raw := h.call(method, path, body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return code, m
}

func (h *skillHarness) createSkill(body map[string]any) map[string]any {
	h.t.Helper()
	code, m := h.obj(http.MethodPost, "/api/v1/tomte-skills", body)
	if code != http.StatusCreated {
		h.t.Fatalf("create skill: status = %d, body = %v", code, m)
	}
	return m
}

func skillArr(m map[string]any, key string) []any {
	return m[key].([]any)
}

func (h *skillHarness) createTomte(body map[string]any) map[string]any {
	h.t.Helper()
	code, m := h.obj(http.MethodPost, "/api/v1/tomtes", body)
	if code != http.StatusCreated {
		h.t.Fatalf("create tomte: status = %d, body = %v", code, m)
	}
	return m
}

// --- REST contract ------------------------------------------------------------------

func TestTomteSkillListEmptyIsNotNil(t *testing.T) {
	h := newSkillHarness(t)
	code, m := h.obj(http.MethodGet, "/api/v1/tomte-skills", nil)
	if code != http.StatusOK {
		t.Fatalf("list: status = %d", code)
	}
	arr, ok := m["skills"].([]any)
	if !ok || arr == nil {
		t.Fatalf("list must return a non-nil skills array: %v", m)
	}
	if len(arr) != 0 {
		t.Fatalf("fresh store listed %d skills", len(arr))
	}
}

func TestTomteSkillCRUDRoundTrip(t *testing.T) {
	h := newSkillHarness(t)
	created := h.createSkill(map[string]any{
		"name":        "  PR Hygiene Check  ",
		"description": " Verify tests, lint, and gitleaks before opening a PR. ",
		"body_md":     "## Steps\n1. go test\n2. gitleaks",
		"tomte_ids":   []any{},
		"enabled":     true,
	})
	id := str(created, "id")
	if !strings.HasPrefix(id, "tskill_") {
		t.Fatalf("skill id = %q, want tskill_ prefix", id)
	}
	if str(created, "name") != "PR Hygiene Check" {
		t.Fatalf("name not trimmed: %q", str(created, "name"))
	}
	if str(created, "description") != "Verify tests, lint, and gitleaks before opening a PR." {
		t.Fatalf("description = %q", str(created, "description"))
	}
	if str(created, "body_md") != "## Steps\n1. go test\n2. gitleaks" {
		t.Fatalf("body_md = %q", str(created, "body_md"))
	}
	if tm, ok := created["tomte_ids"].([]any); !ok || len(tm) != 0 {
		t.Fatalf("tomte_ids = %v, want []", created["tomte_ids"])
	}
	if created["enabled"] != true {
		t.Fatalf("enabled = %v, want true", created["enabled"])
	}
	if str(created, "created_at") == "" || str(created, "updated_at") == "" {
		t.Fatalf("timestamps missing: %v", created)
	}

	// GET lists it.
	code, m := h.obj(http.MethodGet, "/api/v1/tomte-skills", nil)
	if code != http.StatusOK || len(skillArr(m, "skills")) != 1 {
		t.Fatalf("list = %d/%d", code, len(m["skills"].([]any)))
	}

	// PATCH updates partially; created_at survives, updated_at changes.
	code, m = h.obj(http.MethodPatch, "/api/v1/tomte-skills/"+id, map[string]any{
		"description": "Now with secret scanning.",
		"enabled":     false,
	})
	if code != http.StatusOK {
		t.Fatalf("patch: status = %d body = %v", code, m)
	}
	if str(m, "description") != "Now with secret scanning." || m["enabled"] != false {
		t.Fatalf("patched = %v", m)
	}
	if str(m, "name") != "PR Hygiene Check" {
		t.Fatalf("patch wiped untouched name: %v", m)
	}
	if str(m, "created_at") != str(created, "created_at") {
		t.Fatalf("created_at changed: %v vs %v", m["created_at"], created["created_at"])
	}

	// DELETE removes it; second DELETE is 404.
	code, _ = h.call(http.MethodDelete, "/api/v1/tomte-skills/"+id, nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete: status = %d", code)
	}
	code, raw := h.call(http.MethodDelete, "/api/v1/tomte-skills/"+id, nil)
	if code != http.StatusNotFound {
		t.Fatalf("second delete: status = %d body = %s", code, raw)
	}
	code, m = h.obj(http.MethodPatch, "/api/v1/tomte-skills/tskill_missing", map[string]any{"name": "x"})
	if code != http.StatusNotFound {
		t.Fatalf("patch missing: status = %d body = %v", code, m)
	}
}

func TestTomteSkillValidation(t *testing.T) {
	h := newSkillHarness(t)
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"missing name", map[string]any{"description": "d"}},
		{"empty name", map[string]any{"name": "   "}},
		{"multiline name", map[string]any{"name": "two\nlines"}},
		{"name too long", map[string]any{"name": strings.Repeat("x", 81)}},
		{"multiline description", map[string]any{"name": "ok", "description": "a\r\nb"}},
		{"description too long", map[string]any{"name": "ok", "description": strings.Repeat("y", 241)}},
		{"body too large", map[string]any{"name": "ok", "body_md": strings.Repeat("z", 32*1024+1)}},
		{"unknown field", map[string]any{"name": "ok", "bogus": true}},
	} {
		code, m := h.obj(http.MethodPost, "/api/v1/tomte-skills", tc.body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status = %d body = %v, want 400", tc.name, code, m)
		}
	}
	// Boundary values are accepted.
	code, _ := h.obj(http.MethodPost, "/api/v1/tomte-skills", map[string]any{
		"name": strings.Repeat("n", 80), "description": strings.Repeat("d", 240),
	})
	if code != http.StatusCreated {
		t.Errorf("boundary sizes rejected: %d", code)
	}
}

func TestTomteSkillTomteIDFilter(t *testing.T) {
	h := newSkillHarness(t)
	h.createSkill(map[string]any{"name": "shared"})
	h.createSkill(map[string]any{"name": "scoped-a", "tomte_ids": []string{"tomte_a"}})
	h.createSkill(map[string]any{"name": "scoped-b", "tomte_ids": []string{"tomte_b", "tomte_a"}})

	// Precise assertions: tomte_a sees shared + scoped-a + scoped-b.
	_, raw := h.call(http.MethodGet, "/api/v1/tomte-skills", nil)
	if len(skillArr(func() map[string]any { var m map[string]any; _ = json.Unmarshal(raw, &m); return m }(), "skills")) != 3 {
		t.Fatal("unfiltered list must show all 3 skills")
	}
	_, raw = h.call(http.MethodGet, "/api/v1/tomte-skills?tomte_id=tomte_a", nil)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	arr := skillArr(m, "skills")
	if len(arr) != 3 {
		t.Fatalf("tomte_a sees %d skills, want 3", len(arr))
	}
	_, raw = h.call(http.MethodGet, "/api/v1/tomte-skills?tomte_id=tomte_b", nil)
	_ = json.Unmarshal(raw, &m)
	if len(skillArr(m, "skills")) != 2 {
		t.Fatalf("tomte_b sees wrong set: %v", m["skills"])
	}
	_, raw = h.call(http.MethodGet, "/api/v1/tomte-skills?tomte_id=tomte_z", nil)
	_ = json.Unmarshal(raw, &m)
	if len(skillArr(m, "skills")) != 1 {
		t.Fatalf("unscoped tomte sees %d skills, want only shared", len(skillArr(m, "skills")))
	}
}

// --- prompt injection -----------------------------------------------------------------

func TestTomtePromptPrefixInjectsSkills(t *testing.T) {
	h := newSkillHarness(t)
	tm := h.createTomte(map[string]any{"name": "Skills Tomte", "role": "tester"})
	id := str(tm, "id")
	threadID := str(tm, "thread_id")

	// Before any skill exists the prefix has no skills section.
	if strings.Contains(h.srv.tomtePromptPrefix(threadID), "## Tomte Skills") {
		t.Fatal("prompt prefix has a skills section with no skills")
	}

	h.createSkill(map[string]any{
		"name":        "Beta Skill",
		"description": "Scoped to this tomte.",
		"body_md":     "Do beta things.",
		"tomte_ids":   []string{id},
	})
	h.createSkill(map[string]any{"name": "Alpha Skill", "body_md": "Always first."})
	// A disabled skill never appears.
	dis := h.createSkill(map[string]any{"name": "Off Skill", "body_md": "Never injected.", "enabled": false})
	h.createSkill(map[string]any{"name": "Other Scope", "tomte_ids": []string{"tomte_other"}})

	prefix := h.srv.tomtePromptPrefix(threadID)
	if !strings.Contains(prefix, "## Tomte Skills") {
		t.Fatalf("no skills section in prefix:\n%s", prefix)
	}
	for _, want := range []string{"### Alpha Skill", "Always first.", "### Beta Skill", "Do beta things."} {
		if !strings.Contains(prefix, want) {
			t.Errorf("prefix missing %q:\n%s", want, prefix)
		}
	}
	if strings.Contains(prefix, "Off Skill") {
		t.Error("disabled skill injected")
	}
	if strings.Contains(prefix, "Other Scope") {
		t.Error("foreign-scoped skill injected")
	}
	// Deterministic order: Alpha before Beta.
	if strings.Index(prefix, "Alpha Skill") > strings.Index(prefix, "Beta Skill") {
		t.Errorf("skills not ordered name ASC:\n%s", prefix)
	}
	// The section follows the soul (there is none here, so it must at least
	// come after the gates paragraph).
	if !strings.Contains(prefix, "Report evidence") || strings.Index(prefix, "## Tomte Skills") < strings.Index(prefix, "Report evidence") {
		t.Errorf("skills section misplaced:\n%s", prefix)
	}
	_ = dis
}

func TestTomtePromptPrefixSkillsTruncation(t *testing.T) {
	h := newSkillHarness(t)
	tm := h.createTomte(map[string]any{"name": "Bulk Tomte", "role": "tester"})
	threadID := str(tm, "thread_id")
	// One skill far past the 12 KiB prompt cap (but within the 32 KiB store cap).
	h.createSkill(map[string]any{
		"name":    "Bulk",
		"body_md": strings.Repeat("filler line of text. ", 1500), // ~31 KiB
	})
	prefix := h.srv.tomtePromptPrefix(threadID)
	idx := strings.Index(prefix, "## Tomte Skills")
	if idx < 0 {
		t.Fatal("no skills section")
	}
	sec := prefix[idx:]
	if len(sec) > tomtePromptPrefixSkillsMax+64 {
		t.Fatalf("skills section not bounded: %d bytes", len(sec))
	}
	if !strings.Contains(sec, "truncated at 12 KiB") {
		t.Fatalf("truncation note missing:\n%s", sec[len(sec)-200:])
	}
}

// --- tool wiring ----------------------------------------------------------------------

func TestTomteSkillToolsRegistered(t *testing.T) {
	h := newSkillHarness(t)
	names := h.srv.builtinWorkbenchToolNames(false)
	depth0 := map[string]bool{}
	for _, n := range names {
		depth0[n] = true
	}
	for _, want := range []string{
		tomteSkillListToolName, tomteSkillCreateToolName,
		tomteSkillUpdateToolName, tomteSkillDeleteToolName,
	} {
		if !depth0[want] {
			t.Errorf("depth-0 registry missing %s", want)
		}
	}
	child := map[string]bool{}
	for _, n := range h.srv.builtinWorkbenchToolNames(true) {
		child[n] = true
	}
	if !child[tomteSkillListToolName] {
		t.Error("child registry missing tomte_skill_list")
	}
	for _, mut := range []string{tomteSkillCreateToolName, tomteSkillUpdateToolName, tomteSkillDeleteToolName} {
		if child[mut] {
			t.Errorf("child registry should not carry %s", mut)
		}
	}
}

func TestTomteSkillToolsRoundTrip(t *testing.T) {
	h := newSkillHarness(t)
	s := h.srv
	list := &tomteSkillListTool{server: s}
	out, errStr := runTool(t, list, map[string]any{})
	if errStr != "" {
		t.Fatalf("list empty: %s", errStr)
	}
	if len(skillArr(out, "skills")) != 0 {
		t.Fatalf("fresh library listed %d", len(skillArr(out, "skills")))
	}

	create := &tomteSkillCreateTool{server: s}
	out, errStr = runTool(t, create, map[string]any{
		"name": "Tool Skill", "body_md": "tool body", "enabled": false,
	})
	if errStr != "" {
		t.Fatalf("create: %s", errStr)
	}
	id := str(obj(out, "skill"), "id")
	if !strings.HasPrefix(id, "tskill_") {
		t.Fatalf("tool-created id = %q", id)
	}
	if obj(out, "skill")["enabled"] != false {
		t.Fatalf("create ignored enabled: %v", obj(out, "skill"))
	}

	update := &tomteSkillUpdateTool{server: s}
	out, errStr = runTool(t, update, map[string]any{"skill_id": id, "enabled": true})
	if errStr != "" {
		t.Fatalf("update: %s", errStr)
	}
	if obj(out, "skill")["enabled"] != true {
		t.Fatalf("update ignored enabled: %v", obj(out, "skill"))
	}
	if _, errStr := runTool(t, update, map[string]any{"skill_id": "tskill_nope", "enabled": true}); errStr == "" {
		t.Fatal("update of missing skill succeeded")
	}
	if _, errStr := runTool(t, update, map[string]any{"skill_id": id}); errStr == "" {
		t.Fatal("update with no fields succeeded")
	}

	del := &tomteSkillDeleteTool{server: s}
	if _, errStr := runTool(t, del, map[string]any{"skill_id": id}); errStr != "" {
		t.Fatalf("delete: %s", errStr)
	}
	if _, errStr := runTool(t, del, map[string]any{"skill_id": id}); errStr == "" {
		t.Fatal("second delete succeeded")
	}
}

func runTool(t *testing.T, tool toolpkg.Tool, args map[string]any) (map[string]any, string) {
	t.Helper()
	res := tool.Execute(args)
	if res.Error != "" {
		return nil, res.Error
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("%v output is not JSON: %v\n%v", tool.Name(), err, res.Output)
	}
	return out, ""
}

// TestTomteSkillPolicyTiers pins the policy classification of the four skill
// tools: list free in every mode; create/update/delete free when unmanaged and
// held (with a descriptive reason) in managed/standard; a Tomte's own session
// holds the mutating three even when trusted.
func TestTomteSkillPolicyTiers(t *testing.T) {
	for _, mode := range []string{modeManaged, modeStandard, modeUnmanaged} {
		p := newTieredPolicy(nil, "th_x", "s1", mode, "/ws", nil, nil, nil)
		tier, _, _ := p.classifyEffect(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: tomteSkillListToolName})
		if tier != tierFree {
			t.Errorf("%s: list tier = %q, want free", mode, tier)
		}
	}
	for _, mode := range []string{modeManaged, modeStandard} {
		p := newTieredPolicy(nil, "th_x", "s1", mode, "/ws", nil, nil, nil)
		tier, rule, _ := p.classifyEffect(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: tomteSkillCreateToolName, Args: map[string]any{"name": "S"}})
		if tier != tierHeld || rule != "tomte_skill.create" {
			t.Errorf("%s: create = %q/%q, want held tomte_skill.create", mode, tier, rule)
		}
		tier, rule, _ = p.classifyEffect(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: tomteSkillUpdateToolName, Args: map[string]any{"skill_id": "tskill_1"}})
		if tier != tierHeld || rule != "tomte_skill.update" {
			t.Errorf("%s: update = %q/%q, want held tomte_skill.update", mode, tier, rule)
		}
		tier, rule, _ = p.classifyEffect(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: tomteSkillDeleteToolName, Args: map[string]any{"skill_id": "tskill_1"}})
		if tier != tierHeld || rule != "tomte_skill.delete" {
			t.Errorf("%s: delete = %q/%q, want held tomte_skill.delete", mode, tier, rule)
		}
	}
	p := newTieredPolicy(nil, "th_x", "s1", modeUnmanaged, "/ws", nil, nil, nil)
	for _, tool := range []string{tomteSkillCreateToolName, tomteSkillUpdateToolName, tomteSkillDeleteToolName} {
		tier, _, _ := p.classifyEffect(agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: tool, Args: map[string]any{"name": "S", "skill_id": "tskill_1"}})
		if tier != tierFree {
			t.Errorf("unmanaged: %s tier = %q, want free", tool, tier)
		}
	}
	// A trusted Tomte still holds its own skill mutations (self scope).
	scope := &tomtePolicyScope{TomteID: "tomte_1", ProjectIDs: map[string]bool{}}
	sp := newTieredPolicy(nil, "th_self", "s1", modeUnmanaged, "/ws", nil, nil, nil)
	sp.setTomteScope(scope)
	e := agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: tomteSkillCreateToolName, Args: map[string]any{"name": "S"}}
	tier, rule, _ := sp.classifyEffect(e)
	tier, rule, _ = sp.applyTomteScope(e, tier, rule, "")
	if tier != tierHeld || rule != "tomte.manage.self_scope" {
		t.Errorf("trusted tomte: skill create = %q/%q, want held self_scope", tier, rule)
	}
}

func TestTomteSkillStoreWiring(t *testing.T) {
	// The HTTP create lands in the same store the tools read, and the ids are
	// minted by the shared nextID("tskill") sequence.
	h := newSkillHarness(t)
	m := h.createSkill(map[string]any{"name": "Persisted"})
	id := str(m, "id")
	if !strings.HasPrefix(id, "tskill_") {
		t.Fatalf("id = %q", id)
	}
	got, ok := h.srv.store.GetTomteSkill(id)
	if !ok || got.Name != "Persisted" {
		t.Fatalf("store row = %+v ok=%v", got, ok)
	}
	if _, err := h.srv.store.CreateTomteSkill(storepkg.TomteSkill{Name: ""}); err == nil {
		// An empty name is normalized to "" and inserted (store has no name
		// check); the HTTP layer refuses it. Assert the HTTP refusal above.
		t.Log("store accepts empty name by design; HTTP layer rejects it")
	}
}
