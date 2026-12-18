package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

func TestBuiltinHarnessManifestsParse(t *testing.T) {
	raw := builtinManifests()
	wantIDs := []string{"antigravity", "claude-code", "codex", "opencode"}
	seen := map[string]harness.Manifest{}
	for name, data := range raw {
		m, err := harness.ParseManifest(data, name)
		if err != nil {
			t.Fatalf("ParseManifest(%s): %v", name, err)
		}
		if m.Driver != "acp" || strings.TrimSpace(m.Command) == "" || strings.TrimSpace(m.Name) == "" {
			t.Fatalf("manifest %s incomplete: %+v", name, m)
		}
		if _, dup := seen[m.ID]; dup {
			t.Fatalf("duplicate builtin manifest id %q", m.ID)
		}
		seen[m.ID] = m
	}
	for _, id := range wantIDs {
		if _, ok := seen[id]; !ok {
			t.Fatalf("missing builtin harness manifest %q (got keys: %v)", id, seen)
		}
	}
}

func mcpPost(t *testing.T, url, auth string, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func makeTestTurnIO(srv *Server, ses Session, worktree, turnID string) *sessionTurnIO {
	host := &sessionHost{}
	mapper := newSessionMapper(srv.events, ses, time.Now(), host, func(kind string, payload any) {
		srv.durableToolEvent(ses.ThreadID, ses.ID, kind, payload)
	})
	pol := newTieredPolicy(srv.decisions, ses.ThreadID, ses.ID, ses.Mode, worktree,
		func(kind string, payload any) { mapper.emit(ses.ID, kind, payload) },
		mapper.nextCallID,
		func(kind string, payload map[string]any) {
			srv.event(kind, eventRefs{threadID: ses.ThreadID, sessionID: ses.ID}, payload)
		})
	mapper.policy = pol
	return &sessionTurnIO{server: srv, host: host, ses: ses, turnID: turnID, mapper: mapper, policy: pol}
}

func TestMCPBridgeProtocolToolsListAndTokenScope(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	th := ts.createThread(str(proj, "id"), map[string]any{"title": "Bridge Test"})
	tid := str(th, "id")

	ses := Session{ID: "s_mcp_1", ThreadID: tid, Mode: modeUnmanaged}
	turnIO := makeTestTurnIO(ts.srv, ses, str(th, "worktree_path"), "u_mcp_1")

	srvCfg, cleanup, err := ts.srv.openTurnMCPBridge(context.Background(), turnIO)
	if err != nil {
		t.Fatalf("openTurnMCPBridge: %v", err)
	}
	defer cleanup()

	auth := srvCfg.Headers["Authorization"]
	if srvCfg.Name != builtinMCPServerName || srvCfg.Transport != "http" || auth == "" || !srvCfg.Builtin {
		t.Fatalf("unexpected bridge config: %+v", srvCfg)
	}

	// 1. initialize
	code, initResp := mcpPost(t, srvCfg.URL, auth, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-03-26"},
	})
	if code != http.StatusOK {
		t.Fatalf("initialize status = %d", code)
	}
	res := obj(initResp, "result")
	if str(obj(res, "serverInfo"), "name") != builtinMCPServerName {
		t.Fatalf("serverInfo = %+v", res)
	}

	// 2. notifications/initialized -> 202
	code, _ = mcpPost(t, srvCfg.URL, auth, map[string]any{
		"jsonrpc": "2.0", "method": "notifications/initialized",
	})
	if code != http.StatusAccepted {
		t.Fatalf("notifications/initialized status = %d, want 202", code)
	}

	// 3. ping -> 200
	code, _ = mcpPost(t, srvCfg.URL, auth, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	if code != http.StatusOK {
		t.Fatalf("ping status = %d", code)
	}

	// 4. tools/list -> all P11-P17 tools present for depth-0
	code, listResp := mcpPost(t, srvCfg.URL, auth, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"})
	if code != http.StatusOK {
		t.Fatalf("tools/list status = %d", code)
	}
	toolsRaw, _ := obj(listResp, "result")["tools"].([]any)
	names := map[string]bool{}
	for _, item := range toolsRaw {
		m, _ := item.(map[string]any)
		names[str(m, "name")] = true
	}
	for _, want := range []string{
		"task", "task_status", "task_cancel",
		"watch_pull_request", "link_pull_request",
		"schedule_task", "start_loop", "cancel_loop", "list_loops", "get_loop", "request_secret", "host_exec",
		"html_preview", "html_render",
		"thread_list", "thread_send", "ask_user",
		"thread_launch", "worktree_status", "worktree_list", "worktree_handoff",
	} {
		if !names[want] {
			t.Fatalf("depth-0 MCP tools/list missing %q (total=%d)", want, len(names))
		}
	}

	// 5. tools/call(worktree_status) -> live thread workspace JSON
	code, callResp := mcpPost(t, srvCfg.URL, auth, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{"name": "worktree_status", "arguments": map[string]any{}},
	})
	if code != http.StatusOK {
		t.Fatalf("tools/call status = %d", code)
	}
	callRes := obj(callResp, "result")
	if isErr, _ := callRes["isError"].(bool); isErr {
		t.Fatalf("worktree_status returned isError=true: %+v", callRes)
	}
	content, _ := callRes["content"].([]any)
	text := str(content[0].(map[string]any), "text")
	if !strings.Contains(text, tid) || !strings.Contains(text, `"workspaceOwnership": "owned"`) {
		t.Fatalf("unexpected worktree_status output: %s", text)
	}

	// 6. Wrong auth header -> 401
	code, _ = mcpPost(t, srvCfg.URL, "Bearer wrong-token", map[string]any{"jsonrpc": "2.0", "id": 5, "method": "ping"})
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong auth status = %d, want 401", code)
	}

	// 6b. Missing Authorization header -> 401 (strictly required per D48)
	code, _ = mcpPost(t, srvCfg.URL, "", map[string]any{"jsonrpc": "2.0", "id": 51, "method": "ping"})
	if code != http.StatusUnauthorized {
		t.Fatalf("missing auth header status = %d, want 401", code)
	}

	// 7. Revoke via cleanup -> 401 immediately
	cleanup()
	code, _ = mcpPost(t, srvCfg.URL, auth, map[string]any{"jsonrpc": "2.0", "id": 6, "method": "ping"})
	if code != http.StatusUnauthorized {
		t.Fatalf("post-cleanup status = %d, want 401", code)
	}

	// 8. Child session omits depth-0-only tools
	childSes := Session{ID: "s_mcp_child", ThreadID: tid, Mode: modeUnmanaged, Child: true}
	childIO := makeTestTurnIO(ts.srv, childSes, str(th, "worktree_path"), "u_mcp_2")
	childCfg, childCleanup, err := ts.srv.openTurnMCPBridge(context.Background(), childIO)
	if err != nil {
		t.Fatalf("child openTurnMCPBridge: %v", err)
	}
	defer childCleanup()
	_, childList := mcpPost(t, childCfg.URL, childCfg.Headers["Authorization"], map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/list"})
	childNames := map[string]bool{}
	for _, item := range obj(childList, "result")["tools"].([]any) {
		m, _ := item.(map[string]any)
		childNames[str(m, "name")] = true
	}
	for _, forbidden := range []string{"task", "request_secret", "host_exec", "schedule_task", "start_loop", "cancel_loop", "html_render", "thread_launch", "worktree_handoff"} {
		if childNames[forbidden] {
			t.Fatalf("child MCP tools/list must NOT expose depth-0-only tool %q", forbidden)
		}
	}
	for _, allowed := range []string{"worktree_status", "worktree_list", "thread_list", "ask_user", "html_preview"} {
		if !childNames[allowed] {
			t.Fatalf("child MCP tools/list missing allowed tool %q", allowed)
		}
	}
}

func TestMCPBridgePolicyHeldApprovalQueue(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	code, rootTh := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{
		"title":              "MCP Held Gate",
		"workspace_strategy": map[string]any{"type": "root"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create root thread: %d", code)
	}
	tid := str(rootTh, "id")

	ses := Session{ID: "s_mcp_held", ThreadID: tid, Mode: modeStandard}
	turnIO := makeTestTurnIO(ts.srv, ses, str(rootTh, "worktree_path"), "u_mcp_held")

	srvCfg, cleanup, err := ts.srv.openTurnMCPBridge(context.Background(), turnIO)
	if err != nil {
		t.Fatalf("openTurnMCPBridge: %v", err)
	}
	defer cleanup()

	// Call tierHeld worktree_handoff in standard mode -> must hold in Approval Queue!
	type callOut struct {
		code int
		resp map[string]any
	}
	ch := make(chan callOut, 1)
	go func() {
		c, r := mcpPost(t, srvCfg.URL, srvCfg.Headers["Authorization"], map[string]any{
			"jsonrpc": "2.0", "id": 10, "method": "tools/call",
			"params": map[string]any{
				"name":      worktreeHandoffToolName,
				"arguments": map[string]any{"branch": "feat/mcp-approved"},
			},
		})
		ch <- callOut{c, r}
	}()

	// Wait for the held decision to appear in GET /api/v1/threads/{id}/held.
	var decisionID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, body := ts.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
		decisions, _ := body["decisions"].([]any)
		for _, item := range decisions {
			d, _ := item.(map[string]any)
			if str(d, "status") == "pending" && str(d, "tool") == worktreeHandoffToolName {
				decisionID = str(d, "id")
				break
			}
		}
		if decisionID != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if decisionID == "" {
		t.Fatal("worktree_handoff over MCP bridge did not pause in Approval Queue in standard mode")
	}

	// Approve the held decision -> MCP call unblocks and executes handoff!
	code, _ = ts.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+decisionID+"/decision", map[string]any{
		"verdict": "approve",
	})
	if code != http.StatusOK {
		t.Fatalf("approve decision status = %d", code)
	}

	out := <-ch
	if out.code != http.StatusOK {
		t.Fatalf("post-approval MCP status = %d", out.code)
	}
	res := obj(out.resp, "result")
	if isErr, _ := res["isError"].(bool); isErr {
		t.Fatalf("post-approval worktree_handoff returned isError=true: %+v", res)
	}
	updated, ok := ts.srv.store.GetThread(tid)
	if !ok || updated.Branch != "feat/mcp-approved" || updated.WorkspaceOwnership != storepkg.WorkspaceOwnershipOwned {
		t.Fatalf("post-approval thread = %+v", updated)
	}
}

func TestMCPBridgePolicyModifyAppliesModifiedArgs(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	code, rootTh := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{
		"title":              "MCP Modify Gate",
		"workspace_strategy": map[string]any{"type": "root"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create root thread: %d", code)
	}
	tid := str(rootTh, "id")

	ses := Session{ID: "s_mcp_mod", ThreadID: tid, Mode: modeStandard}
	turnIO := makeTestTurnIO(ts.srv, ses, str(rootTh, "worktree_path"), "u_mcp_mod")
	srvCfg, cleanup, err := ts.srv.openTurnMCPBridge(context.Background(), turnIO)
	if err != nil {
		t.Fatalf("openTurnMCPBridge: %v", err)
	}
	defer cleanup()

	type callOut struct {
		code int
		resp map[string]any
	}
	ch := make(chan callOut, 1)
	go func() {
		c, r := mcpPost(t, srvCfg.URL, srvCfg.Headers["Authorization"], map[string]any{
			"jsonrpc": "2.0", "id": 20, "method": "tools/call",
			"params": map[string]any{
				"name":      worktreeHandoffToolName,
				"arguments": map[string]any{"branch": "feat/original-unmodified"},
			},
		})
		ch <- callOut{c, r}
	}()

	var decisionID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, body := ts.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
		decisions, _ := body["decisions"].([]any)
		for _, item := range decisions {
			d, _ := item.(map[string]any)
			if str(d, "status") == "pending" && str(d, "tool") == worktreeHandoffToolName {
				decisionID = str(d, "id")
				break
			}
		}
		if decisionID != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if decisionID == "" {
		t.Fatal("worktree_handoff did not pause in Approval Queue")
	}

	// Operator modifies the branch argument before executing!
	code, _ = ts.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+decisionID+"/decision", map[string]any{
		"verdict":       "modify",
		"modified_args": map[string]any{"branch": "feat/operator-modified"},
	})
	if code != http.StatusOK {
		t.Fatalf("modify decision status = %d", code)
	}

	out := <-ch
	if out.code != http.StatusOK {
		t.Fatalf("post-modify MCP status = %d", out.code)
	}
	res := obj(out.resp, "result")
	if isErr, _ := res["isError"].(bool); isErr {
		t.Fatalf("post-modify worktree_handoff returned isError=true: %+v", res)
	}
	updated, ok := ts.srv.store.GetThread(tid)
	if !ok || updated.Branch != "feat/operator-modified" {
		t.Fatalf("expected modified branch feat/operator-modified, got %+v", updated)
	}
}

func TestACPHarnessCallsWorkbenchMCPBridgeEndToEnd(t *testing.T) {
	h := newHarnessTestServer(t)

	// Verify /api/v1/harnesses reports builtin_mcp_tools > 0.
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/harnesses")
	if code != http.StatusOK {
		t.Fatalf("list harnesses: %d", code)
	}
	for _, info := range list {
		id := str(info, "id")
		n, _ := info["builtin_mcp_tools"].(float64)
		if id != harness.NativeID && !h.srv.harnessWiresMCPBridge(id) {
			if n != 0 {
				t.Fatalf("harness %s without MCP bridge has builtin_mcp_tools = %v, want 0/omitted (P1-8)", id, info["builtin_mcp_tools"])
			}
			continue
		}
		if int(n) < 20 {
			t.Fatalf("harness %s builtin_mcp_tools = %v, want >= 20", id, info["builtin_mcp_tools"])
		}
	}

	repo := newCommittedRepo(t)
	pid := str(h.openProject(repo, nil), "id")
	th := h.createThread(pid, map[string]any{"title": "ACP MCP Bridge", "harness_id": "fake"})
	tid := str(th, "id")

	// Verify /api/v1/threads/{id}/surface lists builtin_mcp_tools.
	code, surf := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/surface", nil)
	if code != http.StatusOK {
		t.Fatalf("surface: %d", code)
	}
	if tools, _ := surf["builtin_mcp_tools"].([]any); len(tools) < 20 {
		t.Fatalf("surface builtin_mcp_tools len = %d, want >= 20", len(tools))
	}

	// Run an ACP turn where the fake plugin subprocess connects to the bridged
	// Workbench MCP loopback URL (even inside Landlock sandbox!) and calls worktree_status.
	mode := "standard"
	if !h.srv.sandboxReady {
		mode = "unmanaged"
	}
	code, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": mode})
	if code != http.StatusOK {
		t.Fatalf("patch access_mode=%s: %d", mode, code)
	}
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "call workbench mcp"})
	if code != http.StatusAccepted {
		t.Fatalf("post message: %d %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))

	code, msgs := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("get messages: %d", code)
	}
	items, _ := msgs["messages"].([]any)
	var assistantText string
	for _, it := range items {
		m, _ := it.(map[string]any)
		if str(m, "role") == "assistant" {
			assistantText += str(m, "text")
		}
	}
	if !strings.Contains(assistantText, "err1=<nil> err2=<nil> err3=<nil>") {
		t.Fatalf("ACP subprocess failed to reach Workbench MCP bridge: %s", assistantText)
	}
	if !strings.Contains(assistantText, "worktree_handoff") || !strings.Contains(assistantText, tid) {
		t.Fatalf("ACP subprocess MCP response missing bridged tools / thread status: %s", assistantText)
	}
}

type stubMCPTool struct {
	name    string
	output  string
	errText string
}

func (s stubMCPTool) Name() string                  { return s.name }
func (s stubMCPTool) Description() string           { return "stub" }
func (s stubMCPTool) Parameters() map[string]string { return map[string]string{} }
func (s stubMCPTool) Execute(map[string]any) toolpkg.ToolResult {
	return toolpkg.ToolResult{Output: s.output, Error: s.errText}
}

func TestMCPBridgeInlineScreenshotImageBlock(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	th := ts.createThread(str(proj, "id"), map[string]any{"title": "Inline Screenshot Test"})
	tid := str(th, "id")

	artDir := ts.srv.artifactsDir(tid)
	previewDir := filepath.Join(artDir, "previews")
	if err := os.MkdirAll(previewDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-payload")
	shotPath := filepath.Join(previewDir, "preview_vp_test.png")
	if err := os.WriteFile(shotPath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Direct unit checks for safety boundaries.
	outsidePath := filepath.Join(t.TempDir(), "outside.png")
	if err := os.WriteFile(outsidePath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if blocks := mcpInlineScreenshotBlocks(htmlPreviewToolName, `{"screenshotPath":"`+outsidePath+`"}`, artDir); len(blocks) != 0 {
		t.Fatalf("outside screenshot must not be inlined: %+v", blocks)
	}
	escapeLink := filepath.Join(previewDir, "escape.png")
	if err := os.Symlink(outsidePath, escapeLink); err != nil {
		t.Fatal(err)
	}
	if blocks := mcpInlineScreenshotBlocks(htmlPreviewToolName, `{"screenshotPath":"`+escapeLink+`"}`, artDir); len(blocks) != 0 {
		t.Fatalf("symlink escaping artifactsDir must not be inlined: %+v", blocks)
	}
	if blocks := mcpInlineScreenshotBlocks("worktree_status", `{"screenshotPath":"`+shotPath+`"}`, artDir); len(blocks) != 0 {
		t.Fatalf("non-preview tool must not inline images: %+v", blocks)
	}
	if blocks := mcpInlineScreenshotBlocks(previewSnapshotToolName, `{"screenshot_path":"`+shotPath+`"}`, artDir); len(blocks) != 1 {
		t.Fatalf("preview_snapshot screenshot_path should inline 1 image block, got %d", len(blocks))
	}

	// End-to-end JSON-RPC tools/call returning both text and inline image blocks.
	ses := Session{ID: "s_mcp_img", ThreadID: tid, Mode: modeUnmanaged}
	turnIO := makeTestTurnIO(ts.srv, ses, str(th, "worktree_path"), "u_mcp_img")
	reg := toolpkg.NewRegistry()
	payload, _ := json.Marshal(map[string]any{
		"previewId":      "vp_test",
		"contentHeight":  640,
		"screenshotPath": shotPath,
	})
	reg.Register(stubMCPTool{name: htmlPreviewToolName, output: string(payload)})
	url, cleanup, err := ts.srv.mcpBridge.register(&mcpTurnBinding{
		token:        "img-test-token",
		ctx:          context.Background(),
		reg:          reg,
		io:           turnIO,
		artifactsDir: artDir,
	})
	if err != nil {
		t.Fatalf("register bridge: %v", err)
	}
	defer cleanup()

	code, resp := mcpPost(t, url, "Bearer img-test-token", map[string]any{
		"jsonrpc": "2.0", "id": 42, "method": "tools/call",
		"params": map[string]any{"name": htmlPreviewToolName, "arguments": map[string]any{}},
	})
	if code != http.StatusOK {
		t.Fatalf("tools/call status = %d", code)
	}
	res := obj(resp, "result")
	if isErr, _ := res["isError"].(bool); isErr {
		t.Fatalf("unexpected isError=true: %+v", res)
	}
	content, _ := res["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("content len = %d, want 2 (text + image): %+v", len(content), content)
	}
	textBlock := content[0].(map[string]any)
	imgBlock := content[1].(map[string]any)
	if str(textBlock, "type") != "text" || !strings.Contains(str(textBlock, "text"), "vp_test") {
		t.Fatalf("unexpected text block: %+v", textBlock)
	}
	if str(imgBlock, "type") != "image" || str(imgBlock, "mimeType") != "image/png" {
		t.Fatalf("unexpected image block: %+v", imgBlock)
	}
	decoded, err := base64.StdEncoding.DecodeString(str(imgBlock, "data"))
	if err != nil || !bytes.Equal(decoded, pngBytes) {
		t.Fatalf("decoded image mismatch: err=%v len=%d", err, len(decoded))
	}
}

// mcpToolsByName returns tools/list keyed by tool name.
func mcpToolsByName(t *testing.T, cfg harness.MCPServer) map[string]map[string]any {
	t.Helper()
	code, resp := mcpPost(t, cfg.URL, cfg.Headers["Authorization"], map[string]any{"jsonrpc": "2.0", "id": 100, "method": "tools/list"})
	if code != http.StatusOK {
		t.Fatalf("tools/list status = %d", code)
	}
	out := map[string]map[string]any{}
	for _, item := range obj(resp, "result")["tools"].([]any) {
		m, _ := item.(map[string]any)
		out[str(m, "name")] = m
	}
	return out
}

func mcpCallText(t *testing.T, cfg harness.MCPServer, id int, tool string, args map[string]any) (string, bool) {
	t.Helper()
	code, resp := mcpPost(t, cfg.URL, cfg.Headers["Authorization"], map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	if code != http.StatusOK {
		t.Fatalf("tools/call %s status = %d", tool, code)
	}
	res := obj(resp, "result")
	isErr, _ := res["isError"].(bool)
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("tools/call %s returned no content: %v", tool, res)
	}
	return str(content[0].(map[string]any), "text"), isErr
}

func TestMCPBridgeTomteTools(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	th := ts.createThread(str(proj, "id"), map[string]any{"title": "Tomte Bridge"})
	tid := str(th, "id")
	wt := str(th, "worktree_path")

	all := []string{tomteListToolName, tomteGetToolName, tomteCreateToolName, tomteUpdateToolName,
		tomtePauseToolName, tomteWakeToolName, tomteRunToolName, tomteDeleteToolName}

	open := func(ses Session, turn string) harness.MCPServer {
		cfg, cleanup, err := ts.srv.openTurnMCPBridge(context.Background(), makeTestTurnIO(ts.srv, ses, wt, turn))
		if err != nil {
			t.Fatalf("openTurnMCPBridge: %v", err)
		}
		t.Cleanup(cleanup)
		return cfg
	}

	cfg := open(Session{ID: "s_tm_0", ThreadID: tid, Mode: modeUnmanaged}, "u_tm_0")
	tools := mcpToolsByName(t, cfg)
	for _, n := range all {
		if tools[n] == nil {
			t.Fatalf("depth-0 tools/list missing %q", n)
		}
	}
	required := func(name string) []string {
		var out []string
		schema := obj(tools[name], "inputSchema")
		req, _ := schema["required"].([]any)
		for _, r := range req {
			out = append(out, r.(string))
		}
		return out
	}
	props := func(name string) map[string]any { return obj(obj(tools[name], "inputSchema"), "properties") }
	if got := required(tomteCreateToolName); strings.Join(got, ",") != "name,role" {
		t.Fatalf("tomte_create required = %v, want [name role]", got)
	}
	for _, p := range []string{"name", "role", "soul_md", "project_ids", "harness", "endpoint_id", "model", "autonomy_level", "loop_preset", "paused", "schedule"} {
		if props(tomteCreateToolName)[p] == nil {
			t.Errorf("tomte_create schema missing property %q", p)
		}
	}
	if got := required(tomteUpdateToolName); strings.Join(got, ",") != "tomte_id" || props(tomteUpdateToolName)["schedule"] == nil {
		t.Fatalf("tomte_update required = %v props=%v", got, props(tomteUpdateToolName))
	}
	for _, n := range []string{tomteGetToolName, tomtePauseToolName, tomteWakeToolName, tomteRunToolName, tomteDeleteToolName} {
		if got := required(n); strings.Join(got, ",") != "tomte_id" {
			t.Errorf("%s required = %v, want [tomte_id]", n, got)
		}
	}
	if got := required(tomteRunToolName); len(got) != 1 || props(tomteRunToolName)["prompt"] == nil {
		t.Errorf("tomte_run schema: required=%v props=%v", got, props(tomteRunToolName))
	}
	if got := required(tomteListToolName); len(got) != 0 {
		t.Errorf("tomte_list required = %v, want none", got)
	}

	// tools/call over JSON-RPC: create (unmanaged → free) then list.
	text, isErr := mcpCallText(t, cfg, 101, tomteCreateToolName, map[string]any{
		"name": "Bridge Bea", "role": "Over the wire", "autonomyLevel": "chores",
		"schedule": `{"type":"interval","everyMs":3600000}`,
	})
	if isErr {
		t.Fatalf("tomte_create over MCP failed: %s", text)
	}
	var created struct {
		Tomte   map[string]any `json:"tomte"`
		URLHash string         `json:"url_hash"`
	}
	if err := json.Unmarshal([]byte(text), &created); err != nil || str(created.Tomte, "name") != "Bridge Bea" || created.URLHash != "#tomte/"+str(created.Tomte, "id") {
		t.Fatalf("create result = %s (%v)", text, err)
	}
	text, isErr = mcpCallText(t, cfg, 102, tomteListToolName, map[string]any{})
	if isErr || !strings.Contains(text, "Bridge Bea") || !strings.Contains(text, "available_endpoints") || !strings.Contains(text, "available_harnesses") {
		t.Fatalf("tomte_list over MCP = %v %s", isErr, text)
	}
	if text, isErr = mcpCallText(t, cfg, 103, tomteDeleteToolName, map[string]any{"tomte_id": "tomte_nope"}); !isErr || !strings.Contains(text, "tomte_nope") {
		t.Fatalf("delete of unknown tomte = %v %s", isErr, text)
	}

	// Child sessions get the two read-only tools and nothing that mutates.
	childCfg := open(Session{ID: "s_tm_child", ThreadID: tid, Mode: modeUnmanaged, Child: true}, "u_tm_1")
	childTools := mcpToolsByName(t, childCfg)
	for _, n := range []string{tomteListToolName, tomteGetToolName} {
		if childTools[n] == nil {
			t.Errorf("child tools/list missing read-only %q", n)
		}
	}
	for _, n := range []string{tomteCreateToolName, tomteUpdateToolName, tomtePauseToolName, tomteWakeToolName, tomteRunToolName, tomteDeleteToolName} {
		if childTools[n] != nil {
			t.Errorf("child tools/list must NOT expose %q", n)
		}
	}
	// And a child cannot reach a mutating tool by name either.
	code, resp := mcpPost(t, childCfg.URL, childCfg.Headers["Authorization"], map[string]any{
		"jsonrpc": "2.0", "id": 104, "method": "tools/call",
		"params": map[string]any{"name": tomteCreateToolName, "arguments": map[string]any{"name": "Sneaky", "role": "r"}},
	})
	if isErr, _ := obj(resp, "result")["isError"].(bool); code == http.StatusOK && !isErr && resp["error"] == nil {
		t.Fatalf("child tools/call tomte_create succeeded: %v", resp)
	}
	if n := len(ts.srv.store.ListTomtes()); n != 1 {
		t.Fatalf("tomtes after the child attempt = %d, want 1", n)
	}
}

// TestMCPBridgeTomteCreateIsHeldInStandardMode: in standard mode tomte_create
// pauses in the approval queue and creates nothing until approved.
func TestMCPBridgeTomteCreateIsHeldInStandardMode(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	code, rootTh := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{
		"title": "Tomte Held", "workspace_strategy": map[string]any{"type": "root"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d", code)
	}
	tid := str(rootTh, "id")
	ses := Session{ID: "s_tm_held", ThreadID: tid, Mode: modeStandard}
	cfg, cleanup, err := ts.srv.openTurnMCPBridge(context.Background(), makeTestTurnIO(ts.srv, ses, str(rootTh, "worktree_path"), "u_tm_held"))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	type callOut struct {
		text  string
		isErr bool
	}
	ch := make(chan callOut, 1)
	go func() {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": tomteCreateToolName, "arguments": map[string]any{"name": "Held Hal", "role": "Needs a nod"}},
		})
		req, _ := http.NewRequest(http.MethodPost, cfg.URL, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", cfg.Headers["Authorization"])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			ch <- callOut{err.Error(), true}
			return
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		res := obj(out, "result")
		isErr, _ := res["isError"].(bool)
		content, _ := res["content"].([]any)
		text := ""
		if len(content) > 0 {
			text = str(content[0].(map[string]any), "text")
		}
		ch <- callOut{text, isErr}
	}()

	var decisionID, rule, reason string
	deadline := time.Now().Add(5 * time.Second)
	for decisionID == "" && time.Now().Before(deadline) {
		_, body := ts.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
		decisions, _ := body["decisions"].([]any)
		for _, item := range decisions {
			d, _ := item.(map[string]any)
			if str(d, "status") == "pending" && str(d, "tool") == tomteCreateToolName {
				decisionID, rule, reason = str(d, "id"), str(d, "rule"), str(d, "reason")
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if decisionID == "" {
		t.Fatal("tomte_create was not held in standard mode")
	}
	if rule != "tomte.create" || !strings.Contains(reason, `create tomte "Held Hal" (autonomy=ask_first)`) {
		t.Fatalf("held rule/reason = %q / %q", rule, reason)
	}
	if n := len(ts.srv.store.ListTomtes()); n != 0 {
		t.Fatalf("a held tomte_create already created %d tomtes", n)
	}
	if code, _ := ts.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+decisionID+"/decision", map[string]any{"verdict": "approve"}); code != http.StatusOK {
		t.Fatalf("approve = %d", code)
	}
	out := <-ch
	if out.isErr || !strings.Contains(out.text, "Held Hal") {
		t.Fatalf("approved tomte_create = %v %s", out.isErr, out.text)
	}
	if n := len(ts.srv.store.ListTomtes()); n != 1 {
		t.Fatalf("tomtes after approval = %d, want 1", n)
	}
}

// buildFakeCodexMCPBinary compiles a small standalone fake-codex binary into
// binDir that mimics `codex exec --json`: it reads `-c mcp_servers.workbench.*`
// from argv and the bearer token from the referenced env var, verifies the raw
// token never leaked into argv, exercises initialize / tools/list / tools/call
// against Workbench's live loopback openTurnMCPBridge, and emits Codex NDJSON.
func buildFakeCodexMCPBinary(t *testing.T, binDir string) string {
	t.Helper()
	srcDir := t.TempDir()
	src := `package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

func unquoteTOML(s string) string {
	if u, err := strconv.Unquote(s); err == nil {
		return u
	}
	return strings.Trim(s, "\"")
}

func postJSON(url, auth string, body any) (int, string, error) {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b)), nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("codex-cli 0.99.0-fake")
		return
	}
	var mcpURL, bearerEnv, approvalMode string
	for i := 1; i < len(os.Args); i++ {
		if os.Args[i] == "-c" && i+1 < len(os.Args) {
			i++
			k, v, ok := strings.Cut(os.Args[i], "=")
			if !ok {
				continue
			}
			switch k {
			case "mcp_servers.workbench.url":
				mcpURL = unquoteTOML(v)
			case "mcp_servers.workbench.bearer_token_env_var":
				bearerEnv = unquoteTOML(v)
			case "mcp_servers.workbench.default_tools_approval_mode":
				approvalMode = unquoteTOML(v)
			}
		}
	}
	if mcpURL == "" || bearerEnv == "" || approvalMode != "approve" {
		fmt.Fprintf(os.Stderr, "missing workbench MCP config: url=%q env=%q approval_mode=%q\n", mcpURL, bearerEnv, approvalMode)
		os.Exit(2)
	}
	token := os.Getenv(bearerEnv)
	if token == "" {
		fmt.Fprintf(os.Stderr, "missing env var %s\n", bearerEnv)
		os.Exit(3)
	}
	tokenInArgv := false
	for _, a := range os.Args {
		if strings.Contains(a, token) {
			tokenInArgv = true
		}
	}
	if recordFile := os.Getenv("FAKE_CODEX_CAPTURE_FILE"); recordFile != "" {
		_ = os.WriteFile(recordFile, []byte(mcpURL+"\n"+token+"\n"), 0o600)
	}

	unauthCode, _, err0 := postJSON(mcpURL, "", map[string]any{"jsonrpc": "2.0", "id": 0, "method": "ping"})
	auth := "Bearer " + token
	initCode, initBody, err1 := postJSON(mcpURL, auth, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-03-26"},
	})
	listCode, listBody, err2 := postJSON(mcpURL, auth, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list",
	})

	startEv, _ := json.Marshal(map[string]any{
		"type": "item.started",
		"item": map[string]any{
			"id":        "mcp-1",
			"type":      "mcp_tool_call",
			"server":    "workbench",
			"tool":      "worktree_status",
			"arguments": map[string]any{},
		},
	})
	fmt.Println(string(startEv))

	callCode, callBody, err3 := postJSON(mcpURL, auth, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "worktree_status", "arguments": map[string]any{}},
	})

	var callResult any
	_ = json.Unmarshal([]byte(callBody), &callResult)
	endEv, _ := json.Marshal(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":     "mcp-1",
			"type":   "mcp_tool_call",
			"server": "workbench",
			"tool":   "worktree_status",
			"status": "completed",
			"result": callResult,
		},
	})
	fmt.Println(string(endEv))

	// Also emit an external (non-workbench) mcp_tool_call pair to verify it
	// is STILL reported by parseCodexStreamWithIO while workbench's duplicate
	// NDJSON frames are suppressed in favor of mcp_bridge.go.
	extStartEv, _ := json.Marshal(map[string]any{
		"type": "item.started",
		"item": map[string]any{
			"id":        "ext-1",
			"type":      "mcp_tool_call",
			"server":    "docs",
			"tool":      "search",
			"arguments": map[string]any{"q": "codex"},
		},
	})
	fmt.Println(string(extStartEv))
	extEndEv, _ := json.Marshal(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":     "ext-1",
			"type":   "mcp_tool_call",
			"server": "docs",
			"tool":   "search",
			"status": "completed",
			"result": map[string]any{"hits": 2},
		},
	})
	fmt.Println(string(extEndEv))

	summary := fmt.Sprintf(
		"token_in_argv=%v unauth=%d err0=%v init=%d err1=%v list=%d err2=%v call=%d err3=%v init_body=%s list_body=%s call_body=%s",
		tokenInArgv, unauthCode, err0, initCode, err1, listCode, err2, callCode, err3, initBody, listBody, callBody,
	)
	msgEv, _ := json.Marshal(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id":   "msg-1",
			"type": "agent_message",
			"text": summary,
		},
	})
	fmt.Println(string(msgEv))
	fmt.Println("{\"type\":\"turn.completed\"}")
}
`
	srcFile := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(srcFile, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	binName := "codex"
	if runtime.GOOS == "windows" {
		binName = "codex.exe"
	}
	outBin := filepath.Join(binDir, binName)
	buildCmd := exec.Command("go", "build", "-o", outBin, srcFile)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake codex binary: %v\n%s", err, string(out))
	}
	return outBin
}

// TestCodexCLIEndToEndLiveMCPBridge proves that a real codex-cli turn opens the
// loopback openTurnMCPBridge, injects its bearer token strictly via env var
// (never in argv or the URL path), lets the child call tools/list + tools/call,
// revokes the bridge binding once the turn settles, preserves Codex's unrouted
// turn guarantee, and keeps readOnlyTurnMode ("review") policy-governed.
func TestCodexCLIEndToEndLiveMCPBridge(t *testing.T) {
	binDir := t.TempDir()
	fakeBin := buildFakeCodexMCPBinary(t, binDir)
	captureFile := filepath.Join(t.TempDir(), "bridge_capture.txt")
	t.Setenv("FAKE_CODEX_CAPTURE_FILE", captureFile)

	ts := newTestServerWith(t, nil)
	codexH := NewCodexHarness().(*ossCLIHarness)
	codexH.lookPath = func(string) (string, error) { return fakeBin, nil }
	ts.srv.harnesses[CodexHarnessID] = codexH

	if !ts.srv.harnessWiresMCPBridge(CodexHarnessID) {
		t.Fatalf("harnessWiresMCPBridge(%q) = false, want true", CodexHarnessID)
	}

	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	th := ts.createThread(str(proj, "id"), map[string]any{
		"title":       "Codex Live MCP Bridge",
		"harness_id":  CodexHarnessID,
		"access_mode": modeUnmanaged,
	})
	tid := str(th, "id")

	code, ses := ts.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{
		"text": "list workbench mcp tools and inspect worktree",
	})
	if code != http.StatusAccepted {
		t.Fatalf("post message: %d %v", code, ses)
	}
	waitTerminal(t, ts, str(ses, "id"))

	code, msgs := ts.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("get messages: %d", code)
	}
	items, _ := msgs["messages"].([]any)
	var assistantText string
	for _, it := range items {
		m, _ := it.(map[string]any)
		if str(m, "role") == "assistant" {
			assistantText += str(m, "text")
		}
	}
	for _, want := range []string{
		"token_in_argv=false",
		"unauth=401 err0=<nil>",
		"init=200 err1=<nil>",
		"list=200 err2=<nil>",
		"call=200 err3=<nil>",
		"preview_open",
		"html_preview",
		"host_exec",
		"worktree_status",
		tid,
	} {
		if !strings.Contains(assistantText, want) {
			t.Fatalf("codex-cli MCP bridge response missing %q:\n%s", want, assistantText)
		}
	}

	// Verify the captured URL path did NOT embed the bearer token, and that
	// once the turn settled, the bridge binding was revoked (401).
	rawCap, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatalf("read bridge capture: %v", err)
	}
	capLines := strings.Split(strings.TrimSpace(string(rawCap)), "\n")
	if len(capLines) != 2 {
		t.Fatalf("unexpected capture contents: %q", string(rawCap))
	}
	bridgeURL, bridgeToken := capLines[0], capLines[1]
	if strings.Contains(bridgeURL, bridgeToken) {
		t.Fatalf("bridge URL %q must NOT contain the bearer token %q", bridgeURL, bridgeToken)
	}
	postCode, _ := mcpPost(t, bridgeURL, "Bearer "+bridgeToken, map[string]any{
		"jsonrpc": "2.0", "id": 99, "method": "ping",
	})
	if postCode != http.StatusUnauthorized {
		t.Fatalf("post-turn MCP bridge status = %d, want 401 (revoked)", postCode)
	}

	// Verify Codex's own native turn still recorded harness.unrouted_effect so
	// its guarantee stays honestly reported.
	sesID := str(ses, "id")
	if !ts.srv.store.HasEventKind(sesID, "harness.unrouted_effect") {
		t.Fatalf("codex-cli turn missing harness.unrouted_effect event")
	}

	// Verify persisted tool lifecycle events:
	//  - Built-in "workbench" MCP call has EXACTLY ONE tool_start/tool_end pair
	//    (authoritatively emitted by mcp_bridge.go, matching call_id, unrouted=false)
	//    and ZERO duplicate "workbench/worktree_status" frames from Codex NDJSON.
	//  - External (non-workbench) MCP call ("docs/search") STILL emits its own
	//    tool_start/tool_end pair with matching call_id and unrouted=true.
	type toolFrame struct {
		CallID   string `json:"call_id"`
		Tool     string `json:"tool"`
		OK       bool   `json:"ok"`
		Unrouted bool   `json:"unrouted"`
	}
	var starts, ends []toolFrame
	for _, ev := range ts.srv.store.ListEventsBySession(sesID) {
		if ev.Kind != "tool_start" && ev.Kind != "tool_end" {
			continue
		}
		var f toolFrame
		if err := json.Unmarshal([]byte(ev.Payload), &f); err != nil {
			t.Fatalf("unmarshal %s payload %q: %v", ev.Kind, ev.Payload, err)
		}
		if ev.Kind == "tool_start" {
			starts = append(starts, f)
		} else {
			ends = append(ends, f)
		}
	}
	if len(starts) != 2 || len(ends) != 2 {
		t.Fatalf("persisted tool events = %d starts / %d ends (want 2/2: 1 workbench + 1 external); starts=%+v ends=%+v",
			len(starts), len(ends), starts, ends)
	}
	wbStarts, wbEnds := []toolFrame{}, []toolFrame{}
	extStarts, extEnds := []toolFrame{}, []toolFrame{}
	for _, f := range starts {
		switch f.Tool {
		case "worktree_status":
			wbStarts = append(wbStarts, f)
		case "docs/search":
			extStarts = append(extStarts, f)
		default:
			t.Fatalf("unexpected tool_start tool %q (duplicate workbench frame?): %+v", f.Tool, f)
		}
	}
	for _, f := range ends {
		switch f.Tool {
		case "worktree_status":
			wbEnds = append(wbEnds, f)
		case "docs/search":
			extEnds = append(extEnds, f)
		default:
			t.Fatalf("unexpected tool_end tool %q (duplicate workbench frame?): %+v", f.Tool, f)
		}
	}
	if len(wbStarts) != 1 || len(wbEnds) != 1 {
		t.Fatalf("workbench worktree_status count = %d starts / %d ends, want 1/1", len(wbStarts), len(wbEnds))
	}
	if wbStarts[0].CallID == "" || wbStarts[0].CallID != wbEnds[0].CallID || !wbEnds[0].OK || wbEnds[0].Unrouted {
		t.Fatalf("workbench worktree_status lifecycle mismatch: start=%+v end=%+v", wbStarts[0], wbEnds[0])
	}
	if len(extStarts) != 1 || len(extEnds) != 1 {
		t.Fatalf("external docs/search count = %d starts / %d ends, want 1/1", len(extStarts), len(extEnds))
	}
	if extStarts[0].CallID != "codex-ext-1" || extEnds[0].CallID != "codex-ext-1" || !extEnds[0].OK || !extEnds[0].Unrouted {
		t.Fatalf("external docs/search lifecycle mismatch: start=%+v end=%+v", extStarts[0], extEnds[0])
	}

	// Verify readOnlyTurnMode ("review") still enforces Workbench's policy on
	// openTurnMCPBridge: read-only tools work cleanly, while mutating tools
	// hold for approval (and fail cleanly when denied).
	reviewSes := Session{ID: "s_codex_review", ThreadID: tid, Mode: "review"}
	reviewIO := makeTestTurnIO(ts.srv, reviewSes, str(th, "worktree_path"), "u_codex_review")
	reviewCfg, reviewCleanup, err := ts.srv.openTurnMCPBridge(context.Background(), reviewIO)
	if err != nil {
		t.Fatalf("openTurnMCPBridge(review): %v", err)
	}
	defer reviewCleanup()

	if strings.Contains(reviewCfg.URL, strings.TrimPrefix(reviewCfg.Headers["Authorization"], "Bearer ")) {
		t.Fatalf("review bridge URL %q must not embed bearer secret", reviewCfg.URL)
	}
	roText, roErr := mcpCallText(t, reviewCfg, 201, "worktree_status", map[string]any{})
	if roErr || !strings.Contains(roText, tid) {
		t.Fatalf("review-mode read-only worktree_status failed: isErr=%v text=%s", roErr, roText)
	}

	type callOut struct {
		text  string
		isErr bool
	}
	mutCh := make(chan callOut, 1)
	go func() {
		txt, isErr := mcpCallText(t, reviewCfg, 202, tomteCreateToolName, map[string]any{
			"name": "Review Blocked", "role": "Should not auto-run in review mode",
		})
		mutCh <- callOut{txt, isErr}
	}()
	var heldID string
	deadline := time.Now().Add(5 * time.Second)
	for heldID == "" && time.Now().Before(deadline) {
		_, body := ts.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
		decisions, _ := body["decisions"].([]any)
		for _, item := range decisions {
			d, _ := item.(map[string]any)
			if str(d, "status") == "pending" && str(d, "tool") == tomteCreateToolName {
				heldID = str(d, "id")
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if heldID == "" {
		t.Fatal("mutating MCP tool in review mode was NOT held by Workbench policy")
	}
	if denyCode, _ := ts.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+heldID+"/decision", map[string]any{
		"verdict": "reject",
		"reason":  "read-only review turn",
	}); denyCode != http.StatusOK {
		t.Fatalf("reject held decision status = %d", denyCode)
	}
	mutOut := <-mutCh
	if !mutOut.isErr || !strings.Contains(mutOut.text, "policy denied") {
		t.Fatalf("expected denied mutating tool in review mode, got isErr=%v text=%q", mutOut.isErr, mutOut.text)
	}
}

func TestMCPBridgeToolCallPreservesOutputAndError(t *testing.T) {
	reg := toolpkg.NewRegistry()
	reg.Register(stubMCPTool{
		name:    "worktree_status",
		output:  "stdout lines\n[exit:1 | 0.1s | 12 bytes]",
		errText: "exit status 1",
	})
	reg.Register(stubMCPTool{
		name:    "project_read",
		output:  "",
		errText: "project not found",
	})

	ts := newTestServerWith(t, nil)
	ses := Session{ID: "s_mcp_err", ThreadID: "th_mcp_err", Mode: modeUnmanaged}
	var toolEnds []payloadToolEnd
	mapper := newSessionMapper(ts.srv.events, ses, time.Now(), nil, func(kind string, payload any) {
		if kind != "tool_end" {
			return
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		var te payloadToolEnd
		if err := json.Unmarshal(raw, &te); err != nil {
			t.Fatalf("unmarshal payloadToolEnd: %v", err)
		}
		toolEnds = append(toolEnds, te)
	})
	pol := newTieredPolicy(ts.srv.decisions, ses.ThreadID, ses.ID, ses.Mode, t.TempDir(),
		func(kind string, payload any) { mapper.emit(ses.ID, kind, payload) },
		mapper.nextCallID,
		nil)
	mapper.policy = pol

	bridge := &mcpBridge{}
	bind := &mcpTurnBinding{
		ctx: context.Background(),
		io:  &sessionTurnIO{ses: ses, mapper: mapper, policy: pol},
		reg: reg,
	}

	call := func(id int, toolName string) {
		t.Helper()
		params, _ := json.Marshal(map[string]any{"name": toolName, "arguments": map[string]any{}})
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		rec := httptest.NewRecorder()
		bridge.handleToolCall(rec, req, bind, mcpRPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage(strconv.Itoa(id)),
			Method:  "tools/call",
			Params:  params,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("handleToolCall(%s) status = %d", toolName, rec.Code)
		}
	}

	call(1, "worktree_status")
	call(2, "project_read")

	if len(toolEnds) != 2 {
		t.Fatalf("got %d tool_end events, want 2", len(toolEnds))
	}
	if toolEnds[0].OK {
		t.Errorf("toolEnds[0].OK = true, want false")
	}
	if toolEnds[0].ResultExcerpt != "stdout lines\n[exit:1 | 0.1s | 12 bytes]" {
		t.Errorf("toolEnds[0].ResultExcerpt = %q, want stdout preserved", toolEnds[0].ResultExcerpt)
	}
	if toolEnds[0].Error != "exit status 1" {
		t.Errorf("toolEnds[0].Error = %q, want %q", toolEnds[0].Error, "exit status 1")
	}
	if toolEnds[1].OK {
		t.Errorf("toolEnds[1].OK = true, want false")
	}
	if toolEnds[1].ResultExcerpt != "project not found" {
		t.Errorf("toolEnds[1].ResultExcerpt = %q, want fallback to res.Error", toolEnds[1].ResultExcerpt)
	}
	if toolEnds[1].Error != "project not found" {
		t.Errorf("toolEnds[1].Error = %q, want %q", toolEnds[1].Error, "project not found")
	}
}
