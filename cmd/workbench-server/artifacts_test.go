package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// tinyPNG is a valid 1x1 transparent PNG for local image inlining tests.
var tinyPNG = func() []byte {
	b, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	if err != nil {
		panic(err)
	}
	return b
}()

func seedArtifactThread(t *testing.T, h *testServer, title string) (string, string) {
	t.Helper()
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, map[string]any{"title": title})
	return pid, str(th, "id")
}

func TestArtifactHTMLPreparationThemeAndLocalImageConfinement(t *testing.T) {
	ws := t.TempDir()
	attDir := t.TempDir()
	outside := t.TempDir()

	wsImg := filepath.Join(ws, "chart.png")
	if err := os.WriteFile(wsImg, tinyPNG, 0o600); err != nil {
		t.Fatalf("write wsImg: %v", err)
	}
	attImg := filepath.Join(attDir, "logo.png")
	if err := os.WriteFile(attImg, tinyPNG, 0o600); err != nil {
		t.Fatalf("write attImg: %v", err)
	}
	outsideImg := filepath.Join(outside, "secret.png")
	if err := os.WriteFile(outsideImg, tinyPNG, 0o600); err != nil {
		t.Fatalf("write outsideImg: %v", err)
	}
	escapeLink := filepath.Join(ws, "escape.png")
	if err := os.Symlink(outsideImg, escapeLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	nonImg := filepath.Join(ws, "notes.txt")
	if err := os.WriteFile(nonImg, []byte("plain text"), 0o600); err != nil {
		t.Fatalf("write nonImg: %v", err)
	}

	roots := []string{ws, attDir}

	// 1. Valid HTML with worktree image, attachment CSS url(), and retired copper hex.
	raw := fmt.Sprintf(`<!doctype html>
<html>
<head><style>.old { color: #b25e36; background: url(%s); }</style></head>
<body><img src="%s"><div class="old">Hi</div></body>
</html>`, attImg, wsImg)

	prepared, warnings, err := prepareArtifactHTML(raw, "dark", roots, false)
	if err != nil {
		t.Fatalf("prepareArtifactHTML: %v", err)
	}
	// Retired copper-ember palette warning (D45 §7.5: warn, don't hard-reject).
	if len(warnings) == 0 || !strings.Contains(warnings[0], "#B25E36") {
		t.Fatalf("expected retired copper-ember warning, got %v", warnings)
	}
	// DESIGN.md verbatim tokens + T3 semantic aliases + CSP + live theme sync.
	for _, want := range []string{
		`--ground: #0E1417`,
		`--accent: #31E0A3`,
		`--warn: #FF8B5A`,
		`--crit: #C64040`,
		`--background: var(--ground)`,
		`--chart-1: #31E0A3`,
		`workbench:theme`,
		`connect-src 'none'`,
		`data-theme="dark"`,
		`data:image/png;base64,`,
	} {
		if !strings.Contains(prepared, want) {
			t.Errorf("prepared HTML missing %q", want)
		}
	}
	if strings.Contains(prepared, wsImg) || strings.Contains(prepared, attImg) {
		t.Fatalf("local paths were not replaced with data URIs")
	}

	// 2. Paths outside worktree/attachments MUST be refused loudly (§3.2).
	for _, tc := range []struct {
		name string
		html string
		want string
	}{
		{"etc_passwd", `<img src="/etc/passwd">`, "/etc/passwd"},
		{"home_tilde", `<img src="~/.ssh/id_rsa.png">`, "~/.ssh/id_rsa.png"},
		{"outside_dir", fmt.Sprintf(`<img src="%s">`, outsideImg), outsideImg},
		{"symlink_escape", fmt.Sprintf(`<img src="%s">`, escapeLink), escapeLink},
		{"file_scheme_escape", fmt.Sprintf(`<img src="file://%s">`, outsideImg), outsideImg},
		{"css_url_escape", fmt.Sprintf(`<style>div{background:url("%s")}</style>`, outsideImg), outsideImg},
		{"unsupported_ext", fmt.Sprintf(`<img src="%s">`, nonImg), nonImg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := prepareArtifactHTML(tc.html, "dark", roots, false)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q did not name rejected path %q", err.Error(), tc.want)
			}
		})
	}

	// 3. Raw HTML > 512 KiB cap is refused loudly.
	oversized := "<div>" + strings.Repeat("a", artifactMaxInputBytes+10) + "</div>"
	if _, _, err := prepareArtifactHTML(oversized, "dark", roots, false); err == nil {
		t.Fatal("expected error for oversized HTML")
	}
}

func TestArtifactHTMLPreviewHeadlessChromiumRoundTrip(t *testing.T) {
	if _, err := toolpkg.ResolveChrome(); err != nil {
		t.Skipf("Chromium not available in environment: %v", err)
	}

	h := newTestServerWith(t, nil)
	_, tid := seedArtifactThread(t, h, "preview-thread")
	th, ok := h.srv.store.GetThread(tid)
	if !ok {
		t.Fatalf("thread %s missing", tid)
	}

	// Put a real PNG inside the thread worktree to verify local inlining in preview too.
	wsImg := filepath.Join(th.WorktreePath, "dot.png")
	if err := os.WriteFile(wsImg, tinyPNG, 0o600); err != nil {
		t.Fatalf("write wsImg: %v", err)
	}

	html := fmt.Sprintf(`<!doctype html>
<html>
<head>
<style>
  .card { height: 320px; padding: 16px; background: var(--surface); color: var(--text); border: 1px solid var(--line); }
</style>
</head>
<body>
  <div class="card">
    <h1>Metrics</h1>
    <img src="%s" width="16" height="16">
  </div>
  <script>
    console.log("chart ready", 42);
    console.warn("minor check");
  </script>
</body>
</html>`, wsImg)

	res, err := h.srv.renderHTMLPreview(context.Background(), tid, html, 640, "dark")
	if err != nil {
		t.Fatalf("renderHTMLPreview: %v", err)
	}
	if res.Width != 640 || res.Appearance != "dark" {
		t.Fatalf("unexpected preview metadata: %+v", res)
	}
	if res.ContentHeight < 300 || res.ContentHeight > 360 {
		t.Fatalf("contentHeight = %d, expected ~320", res.ContentHeight)
	}
	pngBytes, err := os.ReadFile(res.ScreenshotPath)
	if err != nil {
		t.Fatalf("read screenshotPath: %v", err)
	}
	if !bytes.HasPrefix(pngBytes, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		t.Fatalf("screenshot is not a valid PNG (%d bytes)", len(pngBytes))
	}

	// Verify console log + warn capture.
	var sawLog, sawWarn bool
	for _, c := range res.Console {
		if c.Level == "log" && strings.Contains(c.Text, "chart ready") {
			sawLog = true
		}
		if c.Level == "warn" && strings.Contains(c.Text, "minor check") {
			sawWarn = true
		}
	}
	if !sawLog || !sawWarn {
		t.Fatalf("expected log + warn console entries, got %+v", res.Console)
	}

	// Serve preview PNG via authenticated operator REST endpoint.
	req := httptest.NewRequest(http.MethodGet, res.ScreenshotURL, nil)
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", res.ScreenshotURL, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("Content-Type = %q, want image/png", ct)
	}
	if nosniff := rec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	if !bytes.Equal(rec.Body.Bytes(), pngBytes) {
		t.Fatalf("served PNG mismatch")
	}

	// Verify preview retention cap (20 files max per thread, oldest evicted).
	previewsDir := h.srv.artifactPreviewsDir(tid)
	baseTime := time.Now().Add(-time.Hour)
	for i := 0; i < 25; i++ {
		p := filepath.Join(previewsDir, fmt.Sprintf("preview_vp_%04d.png", i))
		if err := os.WriteFile(p, tinyPNG, 0o600); err != nil {
			t.Fatalf("write dummy preview: %v", err)
		}
		mt := baseTime.Add(time.Duration(i) * time.Second)
		_ = os.Chtimes(p, mt, mt)
	}
	pruneOldPreviews(previewsDir, previewMaxRetention)
	entries, err := os.ReadDir(previewsDir)
	if err != nil {
		t.Fatalf("readdir previews: %v", err)
	}
	if len(entries) != previewMaxRetention {
		t.Fatalf("retained previews = %d, want %d", len(entries), previewMaxRetention)
	}
}

func TestArtifactChromiumUnavailableLoudFailure(t *testing.T) {
	orig := resolveChromeFn
	resolveChromeFn = func() (string, error) {
		return "", errors.New("no Chromium found (injected test failure)")
	}
	t.Cleanup(func() { resolveChromeFn = orig })

	h := newTestServerWith(t, nil)
	_, tid := seedArtifactThread(t, h, "no-chrome")

	// html_preview MUST fail loudly naming ResolveChrome reason.
	_, err := h.srv.renderHTMLPreview(context.Background(), tid, "<div>Hello</div>", 728, "dark")
	if err == nil || !strings.Contains(err.Error(), "no Chromium found") {
		t.Fatalf("expected loud Chromium unavailable error, got %v", err)
	}

	// html_render MUST still work for self-contained HTML when Chromium is unavailable (§6).
	res, err := h.srv.publishVisualArtifact(context.Background(), tid, "u_1_deadbeef", "s_1_deadbeef", "Offline Chart", "<div>OK</div>", 240)
	if err != nil {
		t.Fatalf("html_render should succeed without Chromium: %v", err)
	}
	if res.ArtifactID == "" || res.Height != 240 {
		t.Fatalf("unexpected render result: %+v", res)
	}
}

func TestArtifactRenderPersistenceRESTDeleteAndTurnCap(t *testing.T) {
	stub := newStubModel(t, 0,
		scriptedReply{
			toolCalls: []agent.ToolCall{{
				ID:   "call_render_1",
				Type: "function",
				Function: agent.ToolCallFunction{
					Name:      htmlRenderToolName,
					Arguments: `{"title":"Latency Breakdown","html":"<div style=\"padding:12px;color:var(--accent)\">p99 = 14ms</div>","height":220}`,
				},
			}},
		},
		scriptedReply{content: "Published the latency breakdown above."},
	)

	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	_, tid := seedArtifactThread(t, h, "render-thread")

	// Default mode is "standard" — html_render MUST run as tierFree without holding.
	if _, err := h.srv.startTurn(context.Background(), tid, "show latency chart", "", "", nil); err != nil {
		t.Fatalf("startTurn: %v", err)
	}
	waitAllTurnsFinished(t, h.srv, tid, 1)

	// Verify REST list returns the published artifact bound to the turn_id.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/threads/"+tid+"/artifacts", nil)
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET artifacts = %d: %s", rec.Code, rec.Body.String())
	}
	var list []visualArtifactView
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("unmarshal artifacts: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("artifacts count = %d, want 1", len(list))
	}
	art := list[0]
	if art.Title != "Latency Breakdown" || art.Height != 220 || art.TurnID == nil || *art.TurnID == "" {
		t.Fatalf("unexpected artifact: %+v", art)
	}

	// Verify /html endpoint carries strict CSP and nosniff headers.
	reqHTML := httptest.NewRequest(http.MethodGet, art.HTMLURL, nil)
	recHTML := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recHTML, reqHTML)
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", art.HTMLURL, recHTML.Code, recHTML.Body.String())
	}
	if ct := recHTML.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if nosniff := recHTML.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", nosniff)
	}
	csp := recHTML.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "connect-src 'none'") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("CSP missing offline hardening: %q", csp)
	}
	if !strings.Contains(recHTML.Body.String(), "p99 = 14ms") {
		t.Fatalf("HTML body missing content")
	}

	// Verify durable persistence across server restart on the same dataDir.
	dataDir := h.srv.DataDir()
	if err := h.srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	srv2, err := NewServer(Config{
		Addr:            "127.0.0.1:0",
		DataDir:         dataDir,
		InferenceURL:    stub.base(),
		InferenceAPIKey: "test-key",
		DefaultModel:    "stub",
	})
	if err != nil {
		t.Fatalf("restart NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv2.Close() })

	reqAfter := httptest.NewRequest(http.MethodGet, "/api/v1/threads/"+tid+"/artifacts/"+art.ID, nil)
	recAfter := httptest.NewRecorder()
	srv2.Handler().ServeHTTP(recAfter, reqAfter)
	if recAfter.Code != http.StatusOK {
		t.Fatalf("GET artifact after restart = %d: %s", recAfter.Code, recAfter.Body.String())
	}

	// Verify 5-per-turn cap (§7.3): 4 more succeed on same turn_id, 6th fails loudly.
	for i := 2; i <= artifactMaxPerTurn; i++ {
		if _, err := srv2.publishVisualArtifact(context.Background(), tid, *art.TurnID, "", fmt.Sprintf("Extra %d", i), "<div>x</div>", 120); err != nil {
			t.Fatalf("artifact #%d failed: %v", i, err)
		}
	}
	if _, err := srv2.publishVisualArtifact(context.Background(), tid, *art.TurnID, "", "Over Cap", "<div>x</div>", 120); err == nil {
		t.Fatal("expected 6th artifact on same turn to fail cap check")
	}

	// Verify DELETE single artifact removes DB row + HTML file.
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v1/threads/"+tid+"/artifacts/"+art.ID, nil)
	recDel := httptest.NewRecorder()
	srv2.Handler().ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusNoContent {
		t.Fatalf("DELETE artifact = %d: %s", recDel.Code, recDel.Body.String())
	}
	if _, err := os.Stat(filepath.Join(srv2.artifactsDir(tid), art.ID+".html")); !os.IsNotExist(err) {
		t.Fatalf("deleted artifact HTML still on disk: %v", err)
	}

	// Verify DELETE thread wipes remaining visual_artifacts rows AND <dataDir>/artifacts/<thread_id>/.
	if err := srv2.deleteThread(context.Background(), tid); err != nil {
		t.Fatalf("deleteThread: %v", err)
	}
	if rem := srv2.store.ListVisualArtifacts(tid); len(rem) != 0 {
		t.Fatalf("visual_artifacts after deleteThread = %d, want 0", len(rem))
	}
	if _, err := os.Stat(srv2.artifactsDir(tid)); !os.IsNotExist(err) {
		t.Fatalf("artifacts dir still exists after deleteThread: %v", err)
	}
}

func TestArtifactPolicyAndChildSessionVisibility(t *testing.T) {
	// Policy: both html_preview and html_render are tierFree in every mode.
	for _, mode := range []string{modeStandard, modeManaged, modeUnmanaged} {
		for _, tool := range []string{htmlPreviewToolName, htmlRenderToolName} {
			tier, _, _ := classify(mode, tool, map[string]any{}, "/tmp/ws")
			if tier != tierFree {
				t.Fatalf("classify(%q, %q) = %q, want %q", mode, tool, tier, tierFree)
			}
		}
	}

	// Child session visibility: html_preview allowed, html_render depth-0 only.
	stub := newStubModel(t, 0,
		scriptedReply{content: "parent done"},
		scriptedReply{content: "child done"},
	)
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	_, parentTID := seedArtifactThread(t, h, "parent")
	if _, err := h.srv.startTurn(context.Background(), parentTID, "PARENT_PROBE", "", "", nil); err != nil {
		t.Fatalf("parent startTurn: %v", err)
	}
	waitAllTurnsFinished(t, h.srv, parentTID, 1)

	// Spawn a real async child via taskTool (P11) and wait for it to finish.
	parentSessions := h.srv.store.ListSessions(parentTID)
	if len(parentSessions) == 0 {
		t.Fatal("expected parent session")
	}
	tt := &taskTool{server: h.srv, parentThreadID: parentTID, parentSession: parentSessions[0]}
	res := tt.Execute(map[string]interface{}{"prompt": "CHILD_PROBE"})
	if res.Error != "" {
		t.Fatalf("taskTool error: %s", res.Error)
	}
	childTasks := h.srv.store.ListChildTasks(parentTID)
	if len(childTasks) != 1 {
		t.Fatalf("expected 1 child task, got %d", len(childTasks))
	}
	taskID := childTasks[0].ID
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		ct, ok := h.srv.store.GetChildTask(taskID)
		if ok && (ct.State == storepkg.ChildTaskDone || ct.State == storepkg.ChildTaskFailed) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	var parentSawPreview, parentSawRender, childSawPreview, childSawRender bool
	stub.mu.Lock()
	bodies := append([]string(nil), stub.bodies...)
	stub.mu.Unlock()
	for _, raw := range bodies {
		var req struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			continue
		}
		isChild := false
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "CHILD_PROBE") {
				isChild = true
			}
		}
		for _, td := range req.Tools {
			switch td.Function.Name {
			case htmlPreviewToolName:
				if isChild {
					childSawPreview = true
				} else {
					parentSawPreview = true
				}
			case htmlRenderToolName:
				if isChild {
					childSawRender = true
				} else {
					parentSawRender = true
				}
			}
		}
	}

	if !parentSawPreview || !parentSawRender {
		t.Fatalf("parent tool defs: preview=%v render=%v, want true/true", parentSawPreview, parentSawRender)
	}
	if !childSawPreview || childSawRender {
		t.Fatalf("child tool defs: preview=%v render=%v, want true/false (html_render is depth-0 only)", childSawPreview, childSawRender)
	}
}

func TestArtifactPinBridgeInjectedAndCSPStaysOffline(t *testing.T) {
	prepared, _, err := prepareArtifactHTML(`<html><head></head><body><button id="go">Go</button></body></html>`, "dark", nil, true)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// Pin bridge present, alongside the untouched theme sync.
	for _, want := range []string{
		`workbench:pin-mode`,
		`workbench:pin-click`,
		`ev.source !== window.parent`,
		`window.parent.postMessage(`,
		`cursor: crosshair`,
		`var(--warn, #FF8B5A)`,
		`ev.preventDefault()`,
		`ev.stopPropagation()`,
		`document.addEventListener("click", onClick, true)`,
		`__workbenchPinBridge`,
		`workbench:theme`,
		`document.documentElement.dataset.theme = d.theme`,
		`data-workbench-theme-sync`,
	} {
		if !strings.Contains(prepared, want) {
			t.Errorf("prepared HTML missing %q", want)
		}
	}
	if n := strings.Count(prepared, `data-workbench-theme-sync`); n != 1 {
		t.Errorf("expected exactly one injected sync script, got %d", n)
	}
	// The script must not open any network path or add retired palette hexes.
	for _, banned := range []string{"fetch(", "XMLHttpRequest", "WebSocket", "sendBeacon", "importScripts"} {
		if strings.Contains(artifactThemeSyncScript, banned) {
			t.Errorf("sync/pin script must not use %q", banned)
		}
	}
	if w := detectRetiredPalette(artifactThemeSyncScript); len(w) != 0 {
		t.Errorf("injected script carries retired palette hex: %v", w)
	}
	if w := detectRetiredPalette(artifactBaseStylesheet); len(w) != 0 {
		t.Errorf("base stylesheet carries retired palette hex: %v", w)
	}

	// CSP is byte-for-byte the strict offline policy.
	const wantCSP = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; connect-src 'none'; form-action 'none'; frame-ancestors 'none'"
	if artifactCSP != wantCSP {
		t.Fatalf("artifactCSP changed:\n got %q\nwant %q", artifactCSP, wantCSP)
	}
	for _, want := range []string{"default-src 'none'", "connect-src 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(prepared, want) {
			t.Errorf("prepared HTML CSP missing %q", want)
		}
	}
}
