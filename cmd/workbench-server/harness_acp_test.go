package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
)

// The test binary doubles as a minimal ACP agent for the server-level
// harness tests: with FAKE_ACP_AGENT set it speaks ACP on stdio.
func TestMain(m *testing.M) {
	// go test does not call main, so the helper the server spawns has to
	// dispatch here. Argv wins over FAKE_ACP_AGENT: the helper inherits
	// that variable and must still apply the sandbox before exec.
	if len(os.Args) > 1 && os.Args[1] == "harness-exec" {
		if err := runHarnessExec(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "workbench-server harness-exec: %v\n", err)
			os.Exit(127)
		}
		return
	}
	if os.Getenv("FAKE_ACP_AGENT") != "" {
		serverFakeAgent()
		os.Exit(0)
	}
	// Test hermeticity: the suite runs on hosts where workbench-server is
	// live, and its unit exports (HIRDFORGE_WORKBENCH_*) leak into every
	// test binary — ResolveConfig then resolves a non-loopback bind and the
	// auth gate arms, so loopback-mode expectations (e.g. the API 404 stub)
	// fail with 401s. Clear all of them before m.Run; tests that exercise a
	// setting set it themselves with t.Setenv.
	for _, kv := range os.Environ() {
		if name, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "HIRDFORGE_WORKBENCH_") {
			os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}

func serverFakeAgent() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<24)
	enc := json.NewEncoder(os.Stdout)
	send := func(v any) { _ = enc.Encode(v) }
	update := func(u map[string]any) {
		send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "s", "update": u}})
	}
	// The prompt says which effect evidence this turn leaves on the record,
	// because the guarantee badge (H4) is measured from that evidence:
	//
	//   "read only"       a read line: no effect, so no gate evidence at all
	//   "ask only"        a pending edit, asked about, then completed by the
	//                     harness — an asked effect
	//   "ask and write"   the same plus a write Workbench performs: asked wins
	//   "write it"        Workbench performs the write through the gate: routed
	//   anything else     an edit performed without asking: unrouted
	//
	// The scenarios that make a request of Workbench end the turn when the
	// reply arrives, so waitID is the request being waited on, promptID the
	// prompt still owed an answer, and next says which half the reply finishes.
	var waitID, promptID float64
	next := ""
	promptText := ""
	resumed := false
	mcpURL := ""
	mcpAuth := ""
	captureMCP := func(params map[string]any) {
		list, _ := params["mcpServers"].([]any)
		for _, item := range list {
			m, _ := item.(map[string]any)
			if m["name"] == "workbench" {
				mcpURL, _ = m["url"].(string)
				if hdrs, ok := m["headers"].([]any); ok {
					for _, h := range hdrs {
						hm, _ := h.(map[string]any)
						if strings.EqualFold(fmt.Sprint(hm["name"]), "Authorization") {
							mcpAuth = fmt.Sprint(hm["value"])
						}
					}
				}
			}
		}
	}
	end := func() {
		reply := "echo: " + promptText
		if resumed {
			reply += " (resumed)"
		}
		update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": reply}})
		send(map[string]any{"jsonrpc": "2.0", "id": promptID, "result": map[string]any{"stopReason": "end_turn"}})
	}
	editCall := func(status string) map[string]any {
		return map[string]any{"sessionUpdate": "tool_call", "toolCallId": "e1", "title": "write", "kind": "edit", "status": status, "rawInput": map[string]any{"filePath": "x.txt"}}
	}
	ask := func() {
		update(editCall("pending"))
		waitID, next = 91, "ask"
		send(map[string]any{"jsonrpc": "2.0", "id": 91, "method": "session/request_permission", "params": map[string]any{
			"sessionId": "s",
			"toolCall":  map[string]any{"toolCallId": "e1", "title": "write", "kind": "edit", "rawInput": map[string]any{"filePath": "x.txt"}},
			"options":   []any{map[string]any{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"}},
		}})
	}
	routeWrite := func() {
		waitID, next = 92, "write"
		send(map[string]any{"jsonrpc": "2.0", "id": 92, "method": "fs/write_text_file", "params": map[string]any{"sessionId": "s", "path": "routed-by-workbench.txt", "content": "written by Workbench\n"}})
	}
	for in.Scan() {
		var m map[string]any
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		id, _ := m["id"].(float64)
		params, _ := m["params"].(map[string]any)
		if m["method"] == nil {
			// A reply to a request this fake made: the turn continues here.
			if id != waitID {
				continue
			}
			waitID = 0
			switch next {
			case "ask":
				update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "e1", "status": "completed"})
				if promptText == "ask and write" {
					routeWrite()
					continue
				}
			case "write":
			default:
				continue
			}
			next = ""
			end()
			continue
		}
		switch m["method"] {
		case "initialize":
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1,
				"agentInfo":         map[string]any{"name": "Fake", "version": "1.2.3"},
				"agentCapabilities": map[string]any{"sessionCapabilities": map[string]any{"resume": map[string]any{}}}}})
		case "session/new":
			captureMCP(params)
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
				"sessionId": "ses_fake_1",
				"configOptions": []any{map[string]any{
					"id": "model", "category": "model", "type": "select", "currentValue": "opencode/big-pickle",
					"options": []any{
						map[string]any{"value": "opencode/big-pickle", "name": "OpenCode/Big Pickle"},
						map[string]any{"value": "opencode-go/kimi-k3", "name": "OpenCode Go/Kimi K3"},
						map[string]any{"value": "gemini-4-neon", "name": "Gemini 4 Neon"},
					},
				}},
			}})
		case "session/set_config_option":
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
		case "session/resume":
			captureMCP(params)
			if params["sessionId"] == "ses_fake_1" {
				resumed = true
				send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
			} else {
				send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32000, "message": "unknown session"}})
			}
		case "session/prompt":
			if p, ok := params["prompt"].([]any); ok && len(p) > 0 {
				promptText, _ = p[0].(map[string]any)["text"].(string)
			}
			promptID = id
			update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "hmm"}})
			update(map[string]any{"sessionUpdate": "plan", "entries": []any{map[string]any{"content": "say it back", "status": "completed"}}})
			switch promptText {
			case "read only":
				update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "e1", "title": "read", "kind": "read", "status": "completed", "rawInput": map[string]any{"filePath": "x.txt"}})
				end()
			case "ask only", "ask and write":
				ask()
			case "write it":
				routeWrite()
			case "call workbench mcp":
				callMCP := func(body map[string]any) (string, error) {
					raw, _ := json.Marshal(body)
					req, err := http.NewRequest(http.MethodPost, mcpURL, bytes.NewReader(raw))
					if err != nil {
						return "", err
					}
					req.Header.Set("Content-Type", "application/json")
					if mcpAuth != "" {
						req.Header.Set("Authorization", mcpAuth)
					}
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						return "", err
					}
					defer resp.Body.Close()
					b, _ := io.ReadAll(resp.Body)
					return fmt.Sprintf("HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(b))), nil
				}
				initOut, err1 := callMCP(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-03-26"}})
				listOut, err2 := callMCP(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
				callOut, err3 := callMCP(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "worktree_status", "arguments": map[string]any{}}})
				reply := fmt.Sprintf("mcp_url=%s err1=%v err2=%v err3=%v init=%s list=%s call=%s", mcpURL, err1, err2, err3, initOut, listOut, callOut)
				update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": reply}})
				send(map[string]any{"jsonrpc": "2.0", "id": promptID, "result": map[string]any{"stopReason": "end_turn"}})
			default:
				// An edit performed without asking: unrouted.
				update(editCall("completed"))
				end()
			}
		}
	}
}

// newHarnessTestServer starts a server whose data dir carries operator
// manifests so the tests never spawn a real harness: "fake" and an override of
// the builtin "opencode", plus any ids a test needs (each runs the same test
// binary as its ACP agent).
func newHarnessTestServer(t *testing.T, ids ...string) *testServer {
	t.Helper()
	if len(ids) == 0 {
		ids = []string{"fake", "opencode", "antigravity", "claude-code", "codex"}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "harnesses"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		m := fmt.Sprintf(`{"id":%q,"name":%q,"driver":"acp","command":%q,"env":{"FAKE_ACP_AGENT":"1"}}`, id, strings.ToUpper(id[:1])+id[1:], self)
		if err := os.WriteFile(filepath.Join(dir, "harnesses", id+".json"), []byte(m), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stub := newStubModel(t, 0)
	return newTestServerWith(t, func(c *Config) {
		c.DataDir = dir
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
}

func TestHarnessListing(t *testing.T) {
	h := newHarnessTestServer(t)
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/harnesses")
	if code != http.StatusOK {
		t.Fatalf("list: %d", code)
	}
	got := map[string]map[string]any{}
	for _, info := range list {
		got[str(info, "id")] = info
	}
	if str(list[0], "id") != harness.NativeID || str(got["native"], "status") != "ready" {
		t.Fatalf("native first and ready: %v", list)
	}
	if str(got["fake"], "status") != "ready" || str(got["fake"], "version") != "1.2.3" {
		t.Fatalf("fake = %v", got["fake"])
	}
	if str(got["opencode"], "name") != "Opencode" {
		t.Fatalf("the operator manifest did not override the builtin: %v", got["opencode"])
	}
	waitForEvent(t, h, "harness.manifest_overridden")
}

func TestHarnessModelsAndPluginModel(t *testing.T) {
	h := newHarnessTestServer(t)
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/harnesses/fake/models")
	if code != http.StatusOK {
		t.Fatalf("models: %d %v", code, list)
	}
	got := map[string]string{}
	for _, m := range list {
		got[str(m, "value")] = str(m, "name")
	}
	if got["opencode/big-pickle"] != "OpenCode/Big Pickle" || got["opencode-go/kimi-k3"] != "OpenCode Go/Kimi K3" {
		t.Fatalf("models = %v", list)
	}
	code, native := h.reqJSONArray(http.MethodGet, "/api/v1/harnesses/native/models")
	if code != http.StatusOK || len(native) != 0 {
		t.Fatalf("native models = %d %v", code, native)
	}

	repo := newCommittedRepo(t)
	pid := str(h.openProject(repo, nil), "id")
	th := h.createThread(pid, map[string]any{"title": "on fake", "harness_id": "fake"})
	tid := str(th, "id")
	code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"model": "opencode/big-pickle"})
	if code != http.StatusOK || str(body, "model_override") != "opencode/big-pickle" {
		t.Fatalf("accept harness model: %d %v", code, body)
	}
	// A native thread can switch harness and model in one PATCH. The model
	// is checked against the harness named in that request.
	sw := h.createThread(pid, map[string]any{"title": "switch"})
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+str(sw, "id"), map[string]any{
		"harness_id": "fake", "model": "opencode-go/kimi-k3",
	})
	if code != http.StatusOK || str(body, "harness_id") != "fake" || str(body, "model_override") != "opencode-go/kimi-k3" || str(body, "access_mode") != "unmanaged" {
		t.Fatalf("switch and select: %d %v", code, body)
	}
	// Slash-less model IDs (Antigravity, Claude Code) validate against the harness catalog.
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"model": "gemini-4-neon"})
	if code != http.StatusOK || str(body, "model_override") != "gemini-4-neon" {
		t.Fatalf("accept slash-less harness model: %d %v", code, body)
	}
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"model": "opencode/nope"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "not offered") {
		t.Fatalf("unknown harness model: %d %v", code, body)
	}
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"model": "unknown-bare-model"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "not offered") {
		t.Fatalf("unknown slash-less harness model: %d %v", code, body)
	}
	// Back to the in-tree loop, the harness id is not a lane.
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"harness_id": "native"})
	if code != http.StatusOK || str(body, "harness_id") != "native" || str(body, "model_override") != "" {
		t.Fatalf("native clears the harness model: %d %v", code, body)
	}
}

func TestHarnessThreadRunsOnPlugin(t *testing.T) {
	h := newHarnessTestServer(t)
	repo := newCommittedRepo(t)
	pid := str(h.openProject(repo, nil), "id")

	code, body := h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{"title": "x", "harness_id": "nope"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "unknown harness") {
		t.Fatalf("unknown harness: %d %v", code, body)
	}

	th := h.createThread(pid, map[string]any{"title": "on fake", "harness_id": "fake"})
	tid := str(th, "id")
	if str(th, "harness_id") != "fake" || str(th, "access_mode") != "unmanaged" {
		t.Fatalf("plugin thread = %v (want harness fake, access unmanaged)", th)
	}
	// D40.4: no standard/managed without the sandbox. Force the gate off
	// so the assertion does not depend on this machine's kernel.
	h.srv.sandboxReady = false
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": "standard"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "sandbox") {
		t.Fatalf("standard on a plugin thread: %d %v", code, body)
	}
	storedMode, _ := h.srv.store.GetThread(tid)
	storedMode.AccessMode = modeStandard
	if err := h.srv.store.UpdateThread(storedMode); err != nil {
		t.Fatal(err)
	}
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "nope"})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "sandbox") {
		t.Fatalf("turn without the sandbox: %d %v", code, body)
	}
	storedMode.AccessMode = modeUnmanaged
	if err := h.srv.store.UpdateThread(storedMode); err != nil {
		t.Fatal(err)
	}
	h.srv.sandboxReady = true

	for _, text := range []string{"first", "second"} {
		code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": text})
		if code != http.StatusAccepted {
			t.Fatalf("post %s: %d %v", text, code, ses)
		}
		waitTerminal(t, h, str(ses, "id"))
	}

	code, view := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("messages: %d", code)
	}
	// The second turn resumed the harness's own session.
	assertTexts(t, view, []string{"first", "echo: first", "second", "echo: second (resumed)"})
	turns := view["turns"].([]any)
	for i, tv := range turns {
		turn := tv.(map[string]any)
		if str(turn, "state") != "finished" || str(turn, "harness_id") != "fake" || str(turn, "harness_version") != "1.2.3" || str(turn, "stop_reason") != "end_turn" {
			t.Fatalf("turn %d record = %v", i, turn)
		}
		lines := turn["tool_lines"].([]any)
		if len(lines) != 2 {
			t.Fatalf("turn %d tool lines = %v", i, lines)
		}
		end := lines[1].(map[string]any)["payload"].(map[string]any)
		if str(end, "call_id") != "acp:e1" || end["unrouted"] != true {
			t.Fatalf("turn %d unrouted edit line = %v", i, end)
		}
		// Reasoning stays out of the assistant text and survives a reload.
		if str(turn, "thought") != "hmm" {
			t.Fatalf("turn %d thought = %v", i, turn["thought"])
		}
		plan, _ := turn["plan"].([]any)
		if len(plan) != 1 || str(plan[0].(map[string]any), "content") != "say it back" || str(plan[0].(map[string]any), "status") != "completed" {
			t.Fatalf("turn %d plan = %v", i, turn["plan"])
		}
	}
	waitForEvent(t, h, "harness.unrouted_effect")
	thread, _ := h.srv.store.GetThread(tid)
	if thread.HarnessSessionRef == nil || *thread.HarnessSessionRef != "ses_fake_1" {
		t.Fatalf("resume ref = %v", thread.HarnessSessionRef)
	}

	// After a turn, the harness cannot change: its memory does not move.
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"harness_id": "native"})
	if code != http.StatusConflict {
		t.Fatalf("switch after turns: %d %v", code, body)
	}

	// Before any turn it can, and switching back to native frees the mode.
	th2 := h.createThread(pid, map[string]any{"title": "switch", "harness_id": "fake"})
	code, body = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+str(th2, "id"), map[string]any{"harness_id": "native", "access_mode": "standard"})
	if code != http.StatusOK || str(body, "harness_id") != "native" || str(body, "access_mode") != "standard" {
		t.Fatalf("switch before turns: %d %v", code, body)
	}
}

// A thread whose harness is no longer installed fails its turn loudly; it
// never falls back to the native loop.
func TestHarnessMissingIsLoud(t *testing.T) {
	h := newHarnessTestServer(t)
	repo := newCommittedRepo(t)
	pid := str(h.openProject(repo, nil), "id")
	th := h.createThread(pid, map[string]any{"title": "ghost", "harness_id": "fake"})
	tid := str(th, "id")
	stored, _ := h.srv.store.GetThread(tid)
	stored.HarnessID = "ghost"
	if err := h.srv.store.UpdateThread(stored); err != nil {
		t.Fatal(err)
	}
	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hi"})
	waitTerminal(t, h, str(ses, "id"))
	code, view := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("messages: %d", code)
	}
	turn := view["turns"].([]any)[0].(map[string]any)
	if str(turn, "state") != "error" {
		t.Fatalf("turn on a missing harness = %v, want error", turn)
	}
	_, s := h.reqJSON(http.MethodGet, "/api/v1/sessions/"+str(ses, "id"), nil)
	if !strings.Contains(str(s, "error"), "not installed") {
		t.Fatalf("session error = %v", s)
	}
}

// TestHarnessGuaranteeBadge (D40, H4): Settings shows the guarantee a harness
// earned from the effects its recent finished turns recorded — never from what
// a manifest claims. Reported for an edit the harness performed without asking,
// asked for a permission the harness asked and Workbench answered, routed for
// an effect Workbench performed through the gate, asked when one turn has both,
// and no badge at all for a plugin harness whose turns recorded no effect
// evidence. Native carries routed before it has any turn.
func TestHarnessGuaranteeBadge(t *testing.T) {
	h := newHarnessTestServer(t, "fake", "asker", "router", "mixed", "reader")
	repo := newCommittedRepo(t)
	pid := str(h.openProject(repo, nil), "id")

	guarantees := func() map[string]map[string]any {
		t.Helper()
		code, list := h.reqJSONArray(http.MethodGet, "/api/v1/harnesses")
		if code != http.StatusOK {
			t.Fatalf("list: %d", code)
		}
		out := map[string]map[string]any{}
		for _, info := range list {
			out[str(info, "id")] = info
		}
		return out
	}
	runTurn := func(harnessID, prompt string) {
		t.Helper()
		th := h.createThread(pid, map[string]any{"title": harnessID + " " + prompt, "harness_id": harnessID})
		tid := str(th, "id")
		code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": prompt})
		if code != http.StatusAccepted {
			t.Fatalf("post %q on %s: %d %v", prompt, harnessID, code, ses)
		}
		waitTerminal(t, h, str(ses, "id"))
	}

	// Before any turn: native is routed by construction, and a plugin harness
	// carries no badge — the field is absent, not an empty string.
	before := guarantees()
	if got := before[harness.NativeID]["guarantee"]; got != harness.GuaranteeRouted {
		t.Errorf("native guarantee = %v, want %q with no turn behind it", got, harness.GuaranteeRouted)
	}
	for _, id := range []string{"fake", "asker", "router", "mixed", "reader"} {
		info, ok := before[id]
		if !ok {
			t.Fatalf("harness %s is not in the list: %v", id, before)
		}
		if _, has := info["guarantee"]; has {
			t.Errorf("harness %s carries guarantee %v before any turn", id, info["guarantee"])
		}
	}

	for _, tc := range []struct{ id, prompt, want string }{
		{"asker", "ask only", harness.GuaranteeAsked},
		{"router", "write it", harness.GuaranteeRouted},
		{"mixed", "ask and write", harness.GuaranteeAsked},
		{"fake", "do it yourself", harness.GuaranteeReported},
	} {
		runTurn(tc.id, tc.prompt)
		info := guarantees()[tc.id]
		if got := info["guarantee"]; got != tc.want {
			t.Errorf("harness %s guarantee = %v, want %q after %q", tc.id, got, tc.want, tc.prompt)
		}
	}

	// A read is not an effect: a turn that only read earns nothing…
	runTurn("reader", "read only")
	reader := guarantees()["reader"]
	if _, has := reader["guarantee"]; has {
		t.Errorf("reader guarantee = %v after a read-only turn, want no badge", reader["guarantee"])
	}
	// …and it does not downgrade what a harness already earned.
	runTurn("router", "read only")
	if got := guarantees()["router"]["guarantee"]; got != harness.GuaranteeRouted {
		t.Errorf("router guarantee = %v after a read-only turn, want %q: a read that was never unrouted is not evidence", got, harness.GuaranteeRouted)
	}
}
