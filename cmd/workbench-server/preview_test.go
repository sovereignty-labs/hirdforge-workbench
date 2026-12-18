package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

func TestP20PreviewPolicyAndMCPExposure(t *testing.T) {
	srv := newTestServerWith(t, nil)

	// Confirm all 16 preview_* tools are exposed by the canonical Workbench tool
	// catalog (used by both native and external MCP harnesses).
	names := srv.srv.builtinWorkbenchToolNames(false)
	want := []string{
		previewStatusToolName,
		previewOpenToolName,
		previewCloseToolName,
		previewNavigateToolName,
		previewSnapshotToolName,
		previewClickToolName,
		previewTypeToolName,
		previewHoverToolName,
		previewPressToolName,
		previewScrollToolName,
		previewSelectToolName,
		previewEvaluateToolName,
		previewWaitForToolName,
		previewResizeToolName,
		previewSetAppearanceToolName,
		previewDialogToolName,
	}
	nameSet := map[string]bool{}
	for _, n := range names {
		nameSet[n] = true
	}
	for _, w := range want {
		if !nameSet[w] {
			t.Fatalf("expected tool %q in builtinWorkbenchToolNames", w)
		}
	}

	// Read-only tools are tierFree in every mode.
	for _, mode := range []string{modeManaged, modeStandard, modeUnmanaged} {
		for _, tool := range []string{previewStatusToolName, previewSnapshotToolName, previewWaitForToolName, previewCloseToolName, previewResizeToolName, previewSetAppearanceToolName} {
			tier, _, _ := classify(mode, tool, map[string]any{}, "/tmp")
			if tier != tierFree {
				t.Errorf("mode=%s tool=%s: got tier %v, want tierFree", mode, tool, tier)
			}
		}
	}

	// Loopback URLs are tierFree; external URLs are tierHeld in standard/managed.
	tier, _, _ := classify(modeStandard, previewOpenToolName, map[string]any{"url": "http://127.0.0.1:3000"}, "/tmp")
	if tier != tierFree {
		t.Errorf("standard preview_open loopback: got %v, want tierFree", tier)
	}
	tier, _, _ = classify(modeStandard, previewOpenToolName, map[string]any{"url": "https://example.com"}, "/tmp")
	if tier != tierHeld {
		t.Errorf("standard preview_open external: got %v, want tierHeld", tier)
	}
	tier, _, _ = classify(modeUnmanaged, previewOpenToolName, map[string]any{"url": "https://example.com"}, "/tmp")
	if tier != tierFree {
		t.Errorf("unmanaged preview_open external: got %v, want tierFree", tier)
	}
	tier, _, _ = classify(modeStandard, previewNavigateToolName, map[string]any{"action": "reload"}, "/tmp")
	if tier != tierFree {
		t.Errorf("standard preview_navigate reload: got %v, want tierFree", tier)
	}
	tier, _, _ = classify(modeStandard, previewClickToolName, map[string]any{"ref": "e1"}, "/tmp")
	if tier != tierHeld {
		t.Errorf("standard preview_click: got %v, want tierHeld", tier)
	}
	tier, _, _ = classify(modeUnmanaged, previewClickToolName, map[string]any{"ref": "e1"}, "/tmp")
	if tier != tierFree {
		t.Errorf("unmanaged preview_click: got %v, want tierFree", tier)
	}
}

func TestP20CollaborativeBrowserEndToEnd(t *testing.T) {
	if _, err := toolpkg.ResolveChrome(); err != nil {
		t.Skipf("Chromium unavailable in test environment: %v", err)
	}

	// Serve a local interactive test page.
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head>
  <title>P20 Collaborative Test Page</title>
  <style>
    body { font-family: sans-serif; background: #fff; color: #111; padding: 20px; }
    @media (prefers-color-scheme: dark) {
      body { background: #111; color: #eee; }
    }
  </style>
</head>
<body>
  <h1 id="heading">Hello Workbench</h1>
  <input id="name-input" type="text" placeholder="Your name" />
  <select id="role-select">
    <option value="dev">Developer</option>
    <option value="ops">Operator</option>
  </select>
  <button id="greet-btn" onclick="document.getElementById('out').textContent = 'Hi ' + document.getElementById('name-input').value + ' (' + document.getElementById('role-select').value + ')'; console.error('synthetic-console-err');">Greet</button>
  <div id="out">Waiting</div>
</body>
</html>`))
	}))
	defer pageSrv.Close()

	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	code, proj := h.reqJSON("POST", "/api/v1/projects", map[string]any{
		"name":          "P20 Browser Project",
		"path":          repo,
		"default_model": "qwen",
	})
	if code != http.StatusCreated {
		t.Fatalf("create project: %d %v", code, proj)
	}
	pid := proj["id"].(string)
	code, thr := h.reqJSON("POST", "/api/v1/projects/"+pid+"/threads", map[string]any{
		"title": "P20 Browser Thread",
	})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d %v", code, thr)
	}
	tid := thr["id"].(string)

	// 1. Open an incognito tab via preview_open tool.
	openTool := &previewOpenTool{server: h.srv, threadID: tid}
	res := openTool.Execute(map[string]any{
		"url":       pageSrv.URL,
		"profileId": "incognito",
		"width":     1024,
		"height":    700,
	})
	if res.Error != "" {
		t.Fatalf("preview_open failed: %s", res.Error)
	}
	var openOut struct {
		Tab previewTabSummary `json:"tab"`
	}
	if err := json.Unmarshal([]byte(res.Output), &openOut); err != nil {
		t.Fatalf("unmarshal open output: %v", err)
	}
	tabID := openOut.Tab.TabID
	if tabID == "" || openOut.Tab.Control.Owner != previewOwnerAgent {
		t.Fatalf("unexpected opened tab: %+v", openOut.Tab)
	}

	// 2. Snapshot with screenshot & find ref locators.
	snapTool := &previewSnapshotTool{server: h.srv, threadID: tid}
	snapRes := snapTool.Execute(map[string]any{
		"tabId":      tabID,
		"screenshot": true,
	})
	if snapRes.Error != "" {
		t.Fatalf("preview_snapshot failed: %s", snapRes.Error)
	}
	var snap previewSnapshotResult
	if err := json.Unmarshal([]byte(snapRes.Output), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if snap.Tab.Title != "P20 Collaborative Test Page" {
		t.Fatalf("snapshot title = %q, want P20 Collaborative Test Page", snap.Tab.Title)
	}
	if snap.ScreenshotPath == "" {
		t.Fatalf("expected saved screenshot path")
	}
	if st, err := os.Stat(snap.ScreenshotPath); err != nil || st.Size() == 0 {
		t.Fatalf("expected non-empty screenshot file at %s: %v", snap.ScreenshotPath, err)
	}

	var inputRef, selectRef, btnRef string
	for _, el := range snap.Elements {
		switch {
		case el.Tag == "input":
			inputRef = el.Ref
		case el.Tag == "select":
			selectRef = el.Ref
		case el.Tag == "button":
			btnRef = el.Ref
		}
	}
	if inputRef == "" || selectRef == "" || btnRef == "" {
		t.Fatalf("missing expected interactive refs in snapshot: %+v", snap.Elements)
	}

	// 3. Drive the page using ref locators: type, select, click, wait_for, evaluate.
	typeTool := &previewTypeTool{server: h.srv, threadID: tid}
	if r := typeTool.Execute(map[string]any{"tabId": tabID, "ref": inputRef, "text": "Kit"}); r.Error != "" {
		t.Fatalf("preview_type failed: %s", r.Error)
	}
	selectTool := &previewSelectTool{server: h.srv, threadID: tid}
	if r := selectTool.Execute(map[string]any{"tabId": tabID, "ref": selectRef, "value": "ops"}); r.Error != "" {
		t.Fatalf("preview_select failed: %s", r.Error)
	}
	clickTool := &previewClickTool{server: h.srv, threadID: tid}
	if r := clickTool.Execute(map[string]any{"tabId": tabID, "ref": btnRef}); r.Error != "" {
		t.Fatalf("preview_click failed: %s", r.Error)
	}
	waitTool := &previewWaitForTool{server: h.srv, threadID: tid}
	if r := waitTool.Execute(map[string]any{"tabId": tabID, "text": "Hi Kit (ops)"}); r.Error != "" {
		t.Fatalf("preview_wait_for failed: %s", r.Error)
	}

	// Verify console error was captured in diagnostics.
	diagSnapRes := snapTool.Execute(map[string]any{"tabId": tabID, "includeDiagnostics": true})
	if !strings.Contains(diagSnapRes.Output, "synthetic-console-err") {
		t.Fatalf("expected console error in diagnostics, got: %s", diagSnapRes.Output)
	}

	// Verify dark appearance emulation works.
	apTool := &previewSetAppearanceTool{server: h.srv, threadID: tid}
	if r := apTool.Execute(map[string]any{"tabId": tabID, "appearance": "dark"}); r.Error != "" {
		t.Fatalf("preview_set_appearance failed: %s", r.Error)
	}
	evalTool := &previewEvaluateTool{server: h.srv, threadID: tid}
	evalRes := evalTool.Execute(map[string]any{
		"tabId":      tabID,
		"expression": `window.matchMedia('(prefers-color-scheme: dark)').matches`,
	})
	if evalRes.Error != "" || !strings.Contains(evalRes.Output, "true") {
		t.Fatalf("expected dark media match true, got out=%s err=%s", evalRes.Output, evalRes.Error)
	}

	// 4. Human takeover guard: REST takeover blocks agent mutations, allows read-only snapshot.
	code, ctrlResp := h.reqJSON("POST", "/api/v1/threads/"+tid+"/preview/tabs/"+tabID+"/control", map[string]any{
		"owner": "human",
	})
	if code != http.StatusOK {
		t.Fatalf("control takeover: %d %v", code, ctrlResp)
	}
	if r := clickTool.Execute(map[string]any{"tabId": tabID, "ref": btnRef}); !strings.Contains(r.Error, "human operator currently has control") {
		t.Fatalf("expected human takeover refusal on click, got out=%s err=%s", r.Output, r.Error)
	}
	if r := snapTool.Execute(map[string]any{"tabId": tabID}); r.Error != "" {
		t.Fatalf("read-only preview_snapshot should still succeed during human takeover: %s", r.Error)
	}

	// Hand control back to agent.
	code, ctrlResp = h.reqJSON("POST", "/api/v1/threads/"+tid+"/preview/tabs/"+tabID+"/control", map[string]any{
		"owner": "agent",
	})
	if code != http.StatusOK {
		t.Fatalf("control release: %d %v", code, ctrlResp)
	}
	if r := evalTool.Execute(map[string]any{"tabId": tabID, "expression": "1+1"}); r.Error != "" {
		t.Fatalf("agent should regain control after release: %s", r.Error)
	}

	// 5. Screencast WebSocket: connect, receive state + JPEG frame, send human click -> auto takeover!
	wsURL := "ws" + strings.TrimPrefix(h.ts.URL, "http") + "/api/v1/threads/" + tid + "/preview/tabs/" + tabID + "/stream"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial preview stream WS: %v", err)
	}
	defer conn.Close()

	gotState := false
	gotFrame := false
	_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	for !(gotState && gotFrame) {
		var msg previewScreencastFrame
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("read preview stream WS (gotState=%v gotFrame=%v): %v", gotState, gotFrame, err)
		}
		if msg.Type == "state" && msg.Tab != nil && msg.Tab.TabID == tabID {
			gotState = true
		}
		if msg.Type == "frame" && len(msg.Data) > 100 {
			gotFrame = true
		}
	}

	// Send human mousePressed over WS and confirm ownership flips to human automatically.
	if err := conn.WriteJSON(previewInputMessage{
		Type:   "mousePressed",
		X:      20,
		Y:      20,
		Button: "left",
	}); err != nil {
		t.Fatalf("write mousePressed over WS: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := h.srv.preview.Status(tid)
		if len(st.Tabs) == 1 && st.Tabs[0].Control.Owner == previewOwnerHuman {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st := h.srv.preview.Status(tid); len(st.Tabs) != 1 || st.Tabs[0].Control.Owner != previewOwnerHuman {
		t.Fatalf("expected WS human click to flip owner to human, got: %+v", st)
	}

	// 6. Close tab via preview_close tool and verify thread has 0 open tabs.
	closeTool := &previewCloseTool{server: h.srv, threadID: tid}
	if r := closeTool.Execute(map[string]any{"tabId": tabID}); r.Error != "" {
		t.Fatalf("preview_close failed: %s", r.Error)
	}
	if st := h.srv.preview.Status(tid); len(st.Tabs) != 0 {
		t.Fatalf("expected 0 tabs after close, got %d", len(st.Tabs))
	}
}

func TestP20PooledChromiumCrashRecovery(t *testing.T) {
	if _, err := toolpkg.ResolveChrome(); err != nil {
		t.Skipf("Chromium unavailable in test environment: %v", err)
	}
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Recovered OK</title></head><body>Alive after crash</body></html>`))
	}))
	defer pageSrv.Close()

	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "Crash Recovery Thread"})
	tid := str(th, "id")

	// Open first tab on persistent profile "crash-rec".
	tab1, err := h.srv.preview.OpenTab(tid, pageSrv.URL, "crash-rec", 800, 600, previewOwnerAgent)
	if err != nil {
		t.Fatalf("first OpenTab failed: %v", err)
	}
	origProc := tab1.proc
	if origProc == nil {
		t.Fatal("expected persistent profile tab to reference pooled proc")
	}

	// Simulate an unexpected Chromium crash (OOM / SIGKILL) without going through CloseTab.
	origProc.rootCancel()
	origProc.allocCancel()
	time.Sleep(150 * time.Millisecond)

	// Next OpenTab on the SAME profile must evict the dead proc, relaunch cleanly, and load the page!
	tab2, err := h.srv.preview.OpenTab(tid, pageSrv.URL, "crash-rec", 800, 600, previewOwnerAgent)
	if err != nil {
		t.Fatalf("recovery OpenTab failed after pooled Chrome crash: %v", err)
	}
	if tab2.proc == nil || tab2.proc == origProc {
		t.Fatalf("expected new pooled proc after eviction, got %v (orig %v)", tab2.proc, origProc)
	}
	snap, err := h.srv.preview.snapshotTab(tab2, false, false)
	if err != nil {
		t.Fatalf("snapshot on recovered tab failed: %v", err)
	}
	if !strings.Contains(snap.Text, "Alive after crash") {
		t.Fatalf("recovered tab text = %q, want 'Alive after crash'", snap.Text)
	}
	// Closing the old dead tab must NOT kill the newly relaunched proc.
	if err := h.srv.preview.CloseTab(tid, tab1.id); err != nil {
		t.Fatalf("CloseTab dead tab1: %v", err)
	}
	if _, err := h.srv.preview.snapshotTab(tab2, false, false); err != nil {
		t.Fatalf("tab2 should remain alive after closing dead tab1: %v", err)
	}
}

func TestP20StatusNeverBlocksOnOpenTab(t *testing.T) {
	if _, err := toolpkg.ResolveChrome(); err != nil {
		t.Skipf("Chromium unavailable in test environment: %v", err)
	}
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "Concurrent Status Thread"})
	tid := str(th, "id")

	done := make(chan error, 1)
	go func() {
		_, err := h.srv.preview.OpenTab(tid, "about:blank", "incognito", 800, 600, previewOwnerAgent)
		done <- err
	}()

	// Hammer Status() concurrently while Chromium is launching: every single call
	// must complete almost instantly because m.mu is never held across chromedp.Run.
	maxDur := time.Duration(0)
	for i := 0; i < 20; i++ {
		t0 := time.Now()
		_ = h.srv.preview.Status(tid)
		if d := time.Since(t0); d > maxDur {
			maxDur = d
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := <-done; err != nil {
		t.Fatalf("concurrent OpenTab failed: %v", err)
	}
	if maxDur > 100*time.Millisecond {
		t.Fatalf("Status() stalled for %v during OpenTab (m.mu held across launch?)", maxDur)
	}
}

func TestP20LoopbackRedirectToExternalBlockedInStandardMode(t *testing.T) {
	if _, err := toolpkg.ResolveChrome(); err != nil {
		t.Skipf("Chromium unavailable in test environment: %v", err)
	}
	// Reachable non-127.0.0.1 target (127.0.0.2 is rejected by isLoopbackPreviewURL
	// so it exercises the exact same post-redirect guard as an external/metadata host
	// without depending on external DNS/network in CI).
	ln, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Skipf("127.0.0.2 bind unavailable: %v", err)
	}
	targetSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body><h1>External Secret</h1></body></html>"))
	}))
	targetSrv.Listener = ln
	targetSrv.Start()
	defer targetSrv.Close()

	// Local loopback server (127.0.0.1) that 302-redirects to the non-loopback target.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/ssrf-target", http.StatusFound)
	}))
	defer redirSrv.Close()

	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "Redirect Guard Thread"})
	tid := str(th, "id")

	openTool := &previewOpenTool{server: h.srv, threadID: tid}
	res := openTool.Execute(map[string]any{"url": "about:blank", "profileId": "incognito"})
	if res.Error != "" {
		t.Fatalf("open about:blank failed: %s", res.Error)
	}

	// Navigating to loopback server that 302s to example.invalid must be blocked in standard mode!
	navTool := &previewNavigateTool{server: h.srv, threadID: tid}
	navRes := navTool.Execute(map[string]any{"url": redirSrv.URL})
	if !strings.Contains(navRes.Error, "blocked in standard mode") {
		t.Fatalf("expected loopback->external redirect to be blocked in standard mode, got err=%q out=%q", navRes.Error, navRes.Output)
	}
	st := h.srv.preview.Status(tid)
	if len(st.Tabs) != 1 || st.Tabs[0].URL != "about:blank" {
		t.Fatalf("expected tab reset to about:blank after blocked redirect, got %+v", st.Tabs)
	}
}

func TestP20WSOriginAndEmptyNavigateValidation(t *testing.T) {
	if _, err := toolpkg.ResolveChrome(); err != nil {
		t.Skipf("Chromium unavailable in test environment: %v", err)
	}
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "WS Origin Thread"})
	tid := str(th, "id")

	tab, err := h.srv.preview.OpenTab(tid, "about:blank", "incognito", 800, 600, previewOwnerHuman)
	if err != nil {
		t.Fatalf("OpenTab: %v", err)
	}

	// 1. Empty REST navigate returns 400 invalid.
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/preview/tabs/"+tab.id+"/navigate", map[string]any{})
	if code != http.StatusBadRequest {
		t.Fatalf("empty navigate status = %d, want 400 (body=%v)", code, body)
	}

	// 2. Cross-origin WebSocket upgrade rejected with 403.
	wsURL := "ws" + strings.TrimPrefix(h.ts.URL, "http") + "/api/v1/threads/" + tid + "/preview/tabs/" + tab.id + "/stream"
	hdr := http.Header{"Origin": []string{"https://evil.example"}}
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err == nil {
		t.Fatal("expected cross-origin preview WS dial to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for cross-origin preview WS, got %+v (err=%v)", resp, err)
	}
}
