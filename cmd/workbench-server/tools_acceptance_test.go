package main

// --- Task 9.9 acceptance (tools contract §9): stub-model sessions -----------
//
// The spec's acceptance lines, proven over the real HTTP + WS surface with a
// scripted stub model:
//   - grep/edit work inside the worktree without a hold in unmanaged
//   - http holds in standard (approve → it runs)
//   - an HTTP MCP server's tools appear in the turn (tool_start/tool_end)
//   - a stdio MCP server's tools appear
//   - a skill file is in the system prompt (§6 format)
//   - a browser navigate+snapshot round-trips on a local fixture page
// Plus: the collision skip and the discovery-failure skip (event present,
// turn proceeds).

import (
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
	"time"

	"github.com/gorilla/websocket"
	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// --- MCP stubs that answer tools/call (the acceptance tests drive a turn) ---

// mcpToolStub is an HTTP MCP server that answers initialize,
// notifications/initialized, tools/list, and tools/call (recording each
// call's name).
type mcpToolStub struct {
	mu     sync.Mutex
	tools  []string
	calls  []string
	server *httptest.Server
}

func newMCPToolStub(t *testing.T, tools ...string) *mcpToolStub {
	t.Helper()
	s := &mcpToolStub{tools: tools}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     interface{}     `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "fixture", "version": "0.1"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusOK)
		case "tools/list":
			list := []map[string]any{}
			for _, tn := range s.tools {
				list = append(list, map[string]any{
					"name": tn, "description": "desc-" + tn,
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
						"q": map[string]any{"type": "string", "description": "query"},
					}},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": list},
			})
		case "tools/call":
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &p)
			s.mu.Lock()
			s.calls = append(s.calls, p.Name)
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "result-of-" + p.Name}},
					"isError": false,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *mcpToolStub) base() string { return s.server.URL }

func (s *mcpToolStub) called(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		if c == name {
			return true
		}
	}
	return false
}

// stdioMCPCallFixture writes a stdio MCP server (newline JSON-RPC) that also
// answers tools/call, and returns the command line that launches it.
func stdioMCPCallFixture(t *testing.T, tools ...string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "mcp_call_fixture.py")
	parts := make([]string, 0, len(tools))
	for _, n := range tools {
		parts = append(parts, fmt.Sprintf("%q", n))
	}
	listLit := "[" + strings.Join(parts, ", ") + "]"
	src := `import sys, json
def read_line():
    line = sys.stdin.readline()
    if not line:
        return None
    return line.strip()
def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()
req = json.loads(read_line())
send({"jsonrpc":"2.0","id":req["id"],"result":{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"fixture","version":"0.1"}}})
read_line()
req = json.loads(read_line())
tools = ` + listLit + `
send({"jsonrpc":"2.0","id":req["id"],"result":{"tools":[{"name":n,"description":"desc-"+n,"inputSchema":{"type":"object","properties":{"q":{"type":"string","description":"query"}}}} for n in tools]}})
while True:
    line = read_line()
    if line is None:
        break
    req = json.loads(line)
    if req.get("id") is None:
        continue
    if req.get("method") == "tools/call":
        name = req.get("params", {}).get("name", "")
        send({"jsonrpc":"2.0","id":req["id"],"result":{"content":[{"type":"text","text":"result-of-"+name}],"isError":False}})
    else:
        send({"jsonrpc":"2.0","id":req["id"],"result":{}})
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatalf("write stdio fixture: %v", err)
	}
	return "python3 " + script
}

// startUnmanagedSession starts a session in the given mode and returns the
// session id, having drained the WS snapshot frame.
func startSession(t *testing.T, h *testServer, tid, mode, task string, conn *websocket.Conn) string {
	t.Helper()
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions",
		map[string]any{"task": task, "mode": mode})
	if code != http.StatusAccepted {
		t.Fatalf("start: status = %d, body = %v", code, ses)
	}
	return str(ses, "id")
}

// findToolEnd returns the tool_end frame for the named tool (nil when absent).
func findToolEnd(frames []wsFrame, tool string) *wsFrame {
	for i := range frames {
		if frames[i].Kind != "tool_end" {
			continue
		}
		var p payloadToolEnd
		if err := json.Unmarshal(frames[i].Payload, &p); err == nil && p.Tool == tool {
			return &frames[i]
		}
	}
	return nil
}

// TestTask99GrepEditNoHoldUnmanaged pins the contract line: grep/edit work
// inside the worktree without a hold in unmanaged. The stub model reads,
// greps, and edits a seeded file; no held_step frame appears and the edit
// lands.
func TestTask99GrepEditNoHoldUnmanaged(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "read", Arguments: `{"path":"target.txt"}`}}}},
		scriptedReply{toolCalls: []agent.ToolCall{{ID: "c2", Type: "function",
			Function: agent.ToolCallFunction{Name: "grep", Arguments: `{"pattern":"original","path":""}`}}}},
		scriptedReply{toolCalls: []agent.ToolCall{{ID: "c3", Type: "function",
			Function: agent.ToolCallFunction{Name: "edit", Arguments: `{"path":"target.txt","old_str":"original line","new_str":"changed line"}`}}}},
		scriptedReply{content: "done"},
	)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")
	wt := str(th, "worktree_path")
	if err := os.WriteFile(filepath.Join(wt, "target.txt"), []byte("original line\n"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second) // snapshot
	sid := startSession(t, h, tid, "unmanaged", "edit it", conn)

	frames := readUntil(t, conn, "session_stopped", 30*time.Second)
	if k := kinds(frames); containsAny(k, "held_step") {
		t.Fatalf("unmanaged grep/edit must not hold; frames = %v", k)
	}
	got, err := os.ReadFile(filepath.Join(wt, "target.txt"))
	if err != nil || !strings.Contains(string(got), "changed line") {
		t.Fatalf("edit did not land: %v %q", err, got)
	}
	waitTerminal(t, h, sid)
}

// TestTask99HTTPHoldsStandard pins the contract line: http holds in standard.
// The stub model calls http; the stream shows held_step (rule http.external),
// the operator approves, and the tool runs (tool_start/tool_end).
func TestTask99HTTPHoldsStandard(t *testing.T) {
	repo := newCommittedRepo(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer target.Close()
	stub := newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "http", Arguments: `{"method":"GET","url":"` + target.URL + `"}`}}}},
		scriptedReply{content: "done"},
	)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
		// P1-1: http blocks loopback by default; the fixture is on loopback, so
		// this test opts in explicitly (the default-block leg has its own tests).
		cfg.AllowPrivateNetwork = true
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second) // snapshot
	sid := startSession(t, h, tid, "standard", "fetch it", conn)

	frames := readUntil(t, conn, "held_step", 30*time.Second)
	hs := frames[len(frames)-1]
	var hp payloadHeldStep
	mustJSON(t, hs.Payload, &hp)
	if hp.Tool != "http" || hp.Rule != ruleHTTPExternal || hp.DecisionID == "" {
		t.Fatalf("held_step = %+v, want the http.external hold with a decision id", hp)
	}
	if _, err := h.srv.decisions.decide(tid, hp.DecisionID, decisionApprove, "", nil); err != nil {
		t.Fatalf("decide: %v", err)
	}
	frames = append(frames, readUntil(t, conn, "tool_end", 30*time.Second)...)
	te := findToolEnd(frames, "http")
	if te == nil {
		t.Fatalf("no tool_end for http after the approved decision; frames = %v", kinds(frames))
	}
	var tep payloadToolEnd
	mustJSON(t, te.Payload, &tep)
	if !tep.OK {
		t.Fatalf("http tool_end ok = false, want true (the approved call ran against the fixture)")
	}
	frames = append(frames, readUntil(t, conn, "session_stopped", 30*time.Second)...)
	waitTerminal(t, h, sid)
}

// TestTask99HTTPMCPToolOnWire pins the contract line: an HTTP MCP server's
// tools appear in the turn. The stub model calls a discovered tool; with the
// server allowlisted in unmanaged the tool is free and runs (tool_start/
// tool_end), and the MCP server receives the tools/call.
func TestTask99HTTPMCPToolOnWire(t *testing.T) {
	repo := newCommittedRepo(t)
	mcp := newMCPToolStub(t, "search")
	stub := newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "search", Arguments: `{"q":"workbench"}`}}}},
		scriptedReply{content: "done"},
	)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	code, _ := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", map[string]any{
		"name": "stub", "transport": "http", "url": mcp.base(), "allow_unmanaged": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("create mcp server: status = %d", code)
	}
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second) // snapshot
	sid := startSession(t, h, tid, "unmanaged", "search it", conn)

	frames := readUntil(t, conn, "session_stopped", 30*time.Second)
	if k := kinds(frames); containsAny(k, "held_step") {
		t.Fatalf("allowlisted MCP tool in unmanaged must not hold; frames = %v", k)
	}
	te := findToolEnd(frames, "search")
	if te == nil {
		t.Fatalf("no tool_end for the MCP tool search; frames = %v", kinds(frames))
	}
	if !mcp.called("search") {
		t.Fatalf("the MCP server never received tools/call for search")
	}
	waitTerminal(t, h, sid)
}

// TestTask99StdioMCPToolOnWire pins the contract line: a stdio MCP server's
// tools appear in the turn. Same shape as the HTTP leg, over the subprocess
// transport.
func TestTask99StdioMCPToolOnWire(t *testing.T) {
	repo := newCommittedRepo(t)
	cmd := stdioMCPCallFixture(t, "lookup")
	stub := newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "lookup", Arguments: `{"q":"workbench"}`}}}},
		scriptedReply{content: "done"},
	)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	code, _ := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", map[string]any{
		"name": "local", "transport": "stdio", "command": cmd, "allow_unmanaged": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("create mcp server: status = %d", code)
	}
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second) // snapshot
	sid := startSession(t, h, tid, "unmanaged", "look it up", conn)

	frames := readUntil(t, conn, "session_stopped", 30*time.Second)
	if k := kinds(frames); containsAny(k, "held_step") {
		t.Fatalf("allowlisted stdio MCP tool in unmanaged must not hold; frames = %v", k)
	}
	te := findToolEnd(frames, "lookup")
	if te == nil {
		t.Fatalf("no tool_end for the stdio MCP tool lookup; frames = %v", kinds(frames))
	}
	waitTerminal(t, h, sid)
}

// TestTask99SkillInSystemPrompt pins the contract line: a skill file is in
// the system prompt. User and project skill files are loaded and appended in
// the §6 format; the stub model's captured request body carries both.
func TestTask99SkillInSystemPrompt(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0, scriptedReply{content: "done"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	// User skill (dataDir/skills) and project skill (repo/.workbench/skills).
	if err := os.MkdirAll(filepath.Join(h.dataDir, "skills"), 0o700); err != nil {
		t.Fatalf("mkdir user skills: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h.dataDir, "skills", "user-skill.md"),
		[]byte("USER-SKILL-MARKER: always say hi\n"), 0o600); err != nil {
		t.Fatalf("write user skill: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".workbench", "skills"), 0o700); err != nil {
		t.Fatalf("mkdir project skills: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".workbench", "skills", "project-skill.md"),
		[]byte("PROJECT-SKILL-MARKER: always say bye\n"), 0o600); err != nil {
		t.Fatalf("write project skill: %v", err)
	}

	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second) // snapshot
	sid := startSession(t, h, tid, "unmanaged", "greet", conn)
	readUntil(t, conn, "session_stopped", 30*time.Second)
	waitTerminal(t, h, sid)

	// The first request carries the system prompt with both skills.
	body := stub.body(1)
	if !strings.Contains(body, "USER-SKILL-MARKER") {
		t.Fatalf("system prompt missing the user skill; body = %q", body)
	}
	if !strings.Contains(body, "PROJECT-SKILL-MARKER") {
		t.Fatalf("system prompt missing the project skill; body = %q", body)
	}
	if !strings.Contains(body, "## Skills") {
		t.Fatalf("system prompt missing the §6 Skills header; body = %q", body)
	}
}

// TestTask99BrowserNavigateSnapshot pins the contract line: a browser
// navigate+snapshot round-trips on a local fixture page. The navigate is held
// (all modes); the operator approves it, it runs, and the snapshot (free)
// returns the fixture's content. Skipped loud when Chromium is unresolvable.
func TestTask99BrowserNavigateSnapshot(t *testing.T) {
	chrome, err := toolpkg.ResolveChrome()
	if err != nil {
		t.Skipf("browser test skipped: Chromium unresolvable: %v", err)
	}
	t.Logf("using Chromium at %s", chrome)

	repo := newCommittedRepo(t)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Fixture</title></head><body><h1>BROWSER-FIXTURE-12345</h1></body></html>`))
	}))
	defer fixture.Close()
	stub := newStubModel(t, 0,
		scriptedReply{toolCalls: []agent.ToolCall{{ID: "c1", Type: "function",
			Function: agent.ToolCallFunction{Name: "browser-navigate", Arguments: `{"url":"` + fixture.URL + `"}`}}}},
		scriptedReply{toolCalls: []agent.ToolCall{{ID: "c2", Type: "function",
			Function: agent.ToolCallFunction{Name: "browser-snapshot", Arguments: `{}`}}}},
		scriptedReply{content: "done"},
	)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
		// P1-2: browser-navigate rejects private hosts by default; the local
		// fixture is on loopback, so this test opts in explicitly.
		cfg.AllowPrivateNetwork = true
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second) // snapshot
	sid := startSession(t, h, tid, "standard", "browse it", conn)

	// The navigate is held; approve it.
	frames := readUntil(t, conn, "held_step", 60*time.Second)
	hs := frames[len(frames)-1]
	var hp payloadHeldStep
	mustJSON(t, hs.Payload, &hp)
	if hp.Tool != "browser-navigate" || hp.DecisionID == "" {
		t.Fatalf("held_step = %+v, want the browser-navigate hold with a decision id", hp)
	}
	if _, err := h.srv.decisions.decide(tid, hp.DecisionID, decisionApprove, "", nil); err != nil {
		t.Fatalf("decide: %v", err)
	}

	// The navigate runs, then the snapshot (free) runs, then the session ends.
	frames = append(frames, readUntil(t, conn, "session_stopped", 60*time.Second)...)
	snap := findToolEnd(frames, "browser-snapshot")
	if snap == nil {
		t.Fatalf("no tool_end for browser-snapshot; frames = %v", kinds(frames))
	}
	var sp payloadToolEnd
	mustJSON(t, snap.Payload, &sp)
	if !sp.OK {
		t.Fatalf("browser-snapshot ok = false; frames = %v", kinds(frames))
	}
	if !strings.Contains(sp.ResultExcerpt, "BROWSER-FIXTURE-12345") {
		t.Fatalf("snapshot did not return the fixture content; excerpt = %q", sp.ResultExcerpt)
	}
	waitTerminal(t, h, sid)
}

// TestTask99MCPCollisionSkip pins the contract line: a name collision with an
// already-registered tool skips the MCP tool, loud (mcp.tool_collision), and
// the turn proceeds. The MCP server exposes a tool named "grep" (colliding
// with the native grep); the collision event is present and the session
// completes.
func TestTask99MCPCollisionSkip(t *testing.T) {
	repo := newCommittedRepo(t)
	mcp := newMCPToolStub(t, "grep") // collides with the native grep
	stub := newStubModel(t, 0, scriptedReply{content: "done"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	code, _ := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", map[string]any{
		"name": "collider", "transport": "http", "url": mcp.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create mcp server: status = %d", code)
	}
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second) // snapshot
	sid := startSession(t, h, tid, "unmanaged", "done", conn)

	// The collision is loud and the turn proceeds.
	waitForEvent(t, h, "mcp.tool_collision")
	readUntil(t, conn, "session_stopped", 30*time.Second)
	waitTerminal(t, h, sid)
}

// TestTask99MCPDiscoveryFailureSkip pins the contract line: an unreachable
// MCP server skips that server, loud (mcp.discovery_failed), and the turn
// proceeds. The server row points at a dead URL; the event is present and the
// session completes.
func TestTask99MCPDiscoveryFailureSkip(t *testing.T) {
	repo := newCommittedRepo(t)
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close() // the URL is now unreachable
	stub := newStubModel(t, 0, scriptedReply{content: "done"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	code, _ := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", map[string]any{
		"name": "dead", "transport": "http", "url": deadURL,
	})
	if code != http.StatusCreated {
		t.Fatalf("create mcp server: status = %d", code)
	}
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	conn := h.dialWS("/api/v1/threads/" + tid + "/events")
	defer conn.Close()
	readWSFrame(t, conn, 10*time.Second) // snapshot
	sid := startSession(t, h, tid, "unmanaged", "done", conn)

	// The discovery failure is loud and the turn proceeds.
	waitForEvent(t, h, "mcp.discovery_failed")
	readUntil(t, conn, "session_stopped", 30*time.Second)
	waitTerminal(t, h, sid)
}
