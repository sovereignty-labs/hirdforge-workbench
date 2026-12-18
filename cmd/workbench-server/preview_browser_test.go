package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// TestPreviewSnapshotScriptClearsStaleRefsAndIncludesSummaryContract is a fast
// pure-Go contract test (no Chromium required) ensuring previewSnapshotScript
// strips every prior data-wb-ref before stamping new refs and discovers native
// <summary> disclosure controls.
func TestPreviewSnapshotScriptClearsStaleRefsAndIncludesSummaryContract(t *testing.T) {
	clearIdx := strings.Index(previewSnapshotScript, "removeAttribute('data-wb-ref')")
	stampIdx := strings.Index(previewSnapshotScript, "setAttribute('data-wb-ref'")
	if clearIdx < 0 {
		t.Fatalf("previewSnapshotScript must clear existing data-wb-ref attributes before stamping")
	}
	if stampIdx < 0 || clearIdx >= stampIdx {
		t.Fatalf("previewSnapshotScript must clear existing data-wb-ref before stamping (clearIdx=%d, stampIdx=%d)", clearIdx, stampIdx)
	}
	if !strings.Contains(previewSnapshotScript, "textarea,summary,") && !strings.Contains(previewSnapshotScript, ",summary") {
		t.Fatalf("previewSnapshotScript must include native <summary> elements in interactive selector list")
	}
}

// TestPreviewSnapshotClearsStaleRefsAndDiscoversSummary exercises a real
// headless Chromium tab to pin two Wave 3.7 QA fixes:
//  1. Re-running preview_snapshot after hiding an earlier element (e.g.
//     Composer Settings hidden in expanded Split) and revealing a new one
//     (Wrap) leaves zero duplicate data-wb-ref attributes anywhere in the DOM
//     and routes preview_click uniquely to the newly visible element.
//  2. Native <details><summary> disclosure triggers (e.g. "Show raw args") are
//     included in preview_snapshot refs and can be toggled via preview_click.
func TestPreviewSnapshotClearsStaleRefsAndDiscoversSummary(t *testing.T) {
	if _, err := toolpkg.ResolveChrome(); err != nil {
		t.Skipf("Chromium unavailable in test environment: %v", err)
	}

	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Preview Snapshot Ref Hygiene</title></head>
<body>
  <div id="composer-pane">
    <button id="settings-btn" onclick="window.__clicked = 'settings'">Settings</button>
  </div>
  <details id="raw-args-details">
    <summary id="raw-args-summary">Show raw args</summary>
    <pre>{"path":"math.js"}</pre>
  </details>
  <button id="wrap-btn" style="display:none" onclick="window.__clicked = 'wrap'">Wrap</button>
</body>
</html>`))
	}))
	defer pageSrv.Close()

	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "Snapshot Ref Hygiene"})
	tid := str(th, "id")

	openTool := &previewOpenTool{server: h.srv, threadID: tid}
	openRes := openTool.Execute(map[string]any{
		"url":       pageSrv.URL,
		"profileId": "incognito",
		"width":     1024,
		"height":    700,
	})
	if openRes.Error != "" {
		t.Fatalf("preview_open failed: %s", openRes.Error)
	}
	var openOut struct {
		Tab previewTabSummary `json:"tab"`
	}
	if err := json.Unmarshal([]byte(openRes.Output), &openOut); err != nil {
		t.Fatalf("unmarshal open output: %v", err)
	}
	tabID := openOut.Tab.TabID

	snapTool := &previewSnapshotTool{server: h.srv, threadID: tid}
	clickTool := &previewClickTool{server: h.srv, threadID: tid}
	evalTool := &previewEvaluateTool{server: h.srv, threadID: tid}

	// Snapshot 1: Settings button and native <summary> are visible; Wrap is hidden.
	snap1Res := snapTool.Execute(map[string]any{"tabId": tabID})
	if snap1Res.Error != "" {
		t.Fatalf("snapshot 1 failed: %s", snap1Res.Error)
	}
	var snap1 previewSnapshotResult
	if err := json.Unmarshal([]byte(snap1Res.Output), &snap1); err != nil {
		t.Fatalf("unmarshal snapshot 1: %v", err)
	}

	var settingsRef, summaryRef string
	for _, el := range snap1.Elements {
		switch {
		case el.Text == "Settings":
			settingsRef = el.Ref
		case el.Tag == "summary":
			summaryRef = el.Ref
			if el.Text != "Show raw args" {
				t.Errorf("summary text = %q, want %q", el.Text, "Show raw args")
			}
			if el.Role != "button" {
				t.Errorf("summary role = %q, want %q", el.Role, "button")
			}
		}
	}
	if settingsRef == "" {
		t.Fatalf("expected Settings button in snapshot 1: %+v", snap1.Elements)
	}
	if summaryRef == "" {
		t.Fatalf("expected <summary> element in snapshot 1: %+v", snap1.Elements)
	}

	// Clicking the discovered <summary> ref toggles <details> open.
	if r := clickTool.Execute(map[string]any{"tabId": tabID, "ref": summaryRef}); r.Error != "" {
		t.Fatalf("clicking <summary> ref %s failed: %s", summaryRef, r.Error)
	}
	openCheck := evalTool.Execute(map[string]any{
		"tabId":      tabID,
		"expression": `document.getElementById('raw-args-details').open`,
	})
	if openCheck.Error != "" || !strings.Contains(openCheck.Output, "true") {
		t.Fatalf("expected <details> to open after clicking summary ref, got out=%q err=%q", openCheck.Output, openCheck.Error)
	}

	// Hide #composer-pane (hiding Settings earlier in DOM) and reveal Wrap later in DOM.
	toggleRes := evalTool.Execute(map[string]any{
		"tabId": tabID,
		"expression": `(function() {
			document.getElementById('composer-pane').style.display = 'none';
			document.getElementById('wrap-btn').style.display = 'inline-block';
			return true;
		})()`,
	})
	if toggleRes.Error != "" {
		t.Fatalf("toggle DOM visibility failed: %s", toggleRes.Error)
	}

	// Snapshot 2: must clear stale data-wb-ref from hidden Settings before stamping Wrap!
	snap2Res := snapTool.Execute(map[string]any{"tabId": tabID})
	if snap2Res.Error != "" {
		t.Fatalf("snapshot 2 failed: %s", snap2Res.Error)
	}
	var snap2 previewSnapshotResult
	if err := json.Unmarshal([]byte(snap2Res.Output), &snap2); err != nil {
		t.Fatalf("unmarshal snapshot 2: %v", err)
	}

	var wrapRef string
	for _, el := range snap2.Elements {
		if el.Text == "Settings" {
			t.Fatalf("hidden Settings button must not appear in snapshot 2: %+v", snap2.Elements)
		}
		if el.Text == "Wrap" {
			wrapRef = el.Ref
		}
	}
	if wrapRef == "" {
		t.Fatalf("expected Wrap button in snapshot 2: %+v", snap2.Elements)
	}

	// Assert zero duplicate data-wb-ref attributes anywhere in the DOM and that
	// hidden Settings no longer retains its old ref.
	dupCheck := evalTool.Execute(map[string]any{
		"tabId": tabID,
		"expression": `(function() {
			var all = Array.prototype.slice.call(document.querySelectorAll('[data-wb-ref]'));
			var counts = {};
			var dups = [];
			for (var i = 0; i < all.length; i++) {
				var r = all[i].getAttribute('data-wb-ref');
				counts[r] = (counts[r] || 0) + 1;
				if (counts[r] > 1) dups.push(r);
			}
			return JSON.stringify({
				total: all.length,
				dups: dups,
				settingsHasRef: document.getElementById('settings-btn').hasAttribute('data-wb-ref'),
				wrapMatches: document.querySelectorAll('[data-wb-ref="' + document.getElementById('wrap-btn').getAttribute('data-wb-ref') + '"]').length
			});
		})()`,
	})
	if dupCheck.Error != "" {
		t.Fatalf("dupCheck evaluate failed: %s", dupCheck.Error)
	}
	var evalWrap struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal([]byte(dupCheck.Output), &evalWrap); err != nil {
		t.Fatalf("unmarshal dupCheck envelope: %v (raw=%s)", err, dupCheck.Output)
	}
	var domReport struct {
		Total          int      `json:"total"`
		Dups           []string `json:"dups"`
		SettingsHasRef bool     `json:"settingsHasRef"`
		WrapMatches    int      `json:"wrapMatches"`
	}
	if err := json.Unmarshal([]byte(evalWrap.Value), &domReport); err != nil {
		t.Fatalf("unmarshal domReport: %v (raw=%s)", err, evalWrap.Value)
	}
	if len(domReport.Dups) != 0 {
		t.Fatalf("expected zero duplicate data-wb-ref attributes, found: %v", domReport.Dups)
	}
	if domReport.Total != len(snap2.Elements) {
		t.Fatalf("stamped [data-wb-ref] count = %d, want %d", domReport.Total, len(snap2.Elements))
	}
	if domReport.SettingsHasRef {
		t.Fatalf("hidden #settings-btn still retained a stale data-wb-ref attribute")
	}
	if domReport.WrapMatches != 1 {
		t.Fatalf("wrap ref matched %d elements, want 1", domReport.WrapMatches)
	}

	// Clicking wrapRef MUST succeed (no layout-object error from hidden Settings)
	// and invoke Wrap's onclick handler.
	if r := clickTool.Execute(map[string]any{"tabId": tabID, "ref": wrapRef}); r.Error != "" {
		t.Fatalf("clicking Wrap ref %s failed: %s", wrapRef, r.Error)
	}
	clickedRes := evalTool.Execute(map[string]any{
		"tabId":      tabID,
		"expression": `window.__clicked`,
	})
	if clickedRes.Error != "" || !strings.Contains(clickedRes.Output, "wrap") {
		t.Fatalf("expected Wrap click handler to run, got out=%q err=%q", clickedRes.Output, clickedRes.Error)
	}
}
