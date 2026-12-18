// P20 (D50) — Collaborative inline browser agent tools (shared by both native
// and external MCP harnesses via workbench_tools.go).
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	previewStatusToolName        = "preview_status"
	previewOpenToolName          = "preview_open"
	previewCloseToolName         = "preview_close"
	previewNavigateToolName      = "preview_navigate"
	previewSnapshotToolName      = "preview_snapshot"
	previewClickToolName         = "preview_click"
	previewTypeToolName          = "preview_type"
	previewHoverToolName         = "preview_hover"
	previewPressToolName         = "preview_press"
	previewScrollToolName        = "preview_scroll"
	previewSelectToolName        = "preview_select"
	previewEvaluateToolName      = "preview_evaluate"
	previewWaitForToolName       = "preview_wait_for"
	previewResizeToolName        = "preview_resize"
	previewSetAppearanceToolName = "preview_set_appearance"
	previewDialogToolName        = "preview_dialog"
)

func parseOptionalFloat(args map[string]interface{}, keys ...string) (float64, bool) {
	for _, k := range keys {
		raw, ok := args[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			return v, true
		case float32:
			return float64(v), true
		case int:
			return float64(v), true
		case int64:
			return float64(v), true
		case json.Number:
			if f, err := v.Float64(); err == nil {
				return f, true
			}
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				return f, true
			}
		}
	}
	return 0, false
}

// --- preview_status ---------------------------------------------------------

type previewStatusTool struct {
	server   *Server
	threadID string
}

func (t *previewStatusTool) Name() string { return previewStatusToolName }
func (t *previewStatusTool) Description() string {
	return "Inspect the thread's collaborative browser tabs, active tab URL/title, control ownership (agent vs human), pending JS dialogs, viewport, profiles, and Chromium availability."
}
func (t *previewStatusTool) Parameters() map[string]string { return map[string]string{} }
func (t *previewStatusTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	return jsonToolOutput(t.server.preview.Status(t.threadID))
}

// --- preview_open -----------------------------------------------------------

type previewOpenTool struct {
	server   *Server
	threadID string
}

func (t *previewOpenTool) Name() string { return previewOpenToolName }
func (t *previewOpenTool) Description() string {
	return "Open a persistent thread-bound collaborative browser tab visible live in the Workbench Operator Web UI. Optional args: url (http/https or about:blank), profileId ('default' persists cookies/logins across tabs, 'incognito' is ephemeral), width, height."
}
func (t *previewOpenTool) Parameters() map[string]string {
	return map[string]string{
		"url": "Optional initial URL to load (http/https; defaults to about:blank)",
	}
}
func (t *previewOpenTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	u := parseOptionalString(args, "url")
	profileID := parseOptionalString(args, "profileId", "profile_id")
	w, _ := parseOptionalInt64(args, "width")
	h, _ := parseOptionalInt64(args, "height")
	tab, err := t.server.preview.OpenTab(t.threadID, u, profileID, int(w), int(h), previewOwnerAgent)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if u != "" {
		if rerr := t.server.enforceLoopbackLanding(t.threadID, tab, u); rerr != nil {
			return toolpkg.ToolResult{Error: rerr.Error()}
		}
	}
	return jsonToolOutput(map[string]any{
		"tab":    tab.summary(),
		"status": t.server.preview.Status(t.threadID),
	})
}

// --- preview_close ----------------------------------------------------------

type previewCloseTool struct {
	server   *Server
	threadID string
}

func (t *previewCloseTool) Name() string { return previewCloseToolName }
func (t *previewCloseTool) Description() string {
	return "Close a collaborative browser tab in this thread. Optional arg: tabId (defaults to the active tab)."
}
func (t *previewCloseTool) Parameters() map[string]string {
	return map[string]string{
		"tabId": "Optional tab ID to close (defaults to the active tab)",
	}
}
func (t *previewCloseTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := t.server.preview.CloseTab(t.threadID, tab.id); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(t.server.preview.Status(t.threadID))
}

// --- preview_navigate -------------------------------------------------------

type previewNavigateTool struct {
	server   *Server
	threadID string
}

func (t *previewNavigateTool) Name() string { return previewNavigateToolName }
func (t *previewNavigateTool) Description() string {
	return "Navigate a collaborative browser tab to a URL or run history action ('back', 'forward', 'reload'). Optional args: tabId, url, action."
}
func (t *previewNavigateTool) Parameters() map[string]string {
	return map[string]string{
		"url": "Full URL to load (http/https); omit when using action='back'|'forward'|'reload'",
	}
}
func (t *previewNavigateTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	u := parseOptionalString(args, "url")
	action := parseOptionalString(args, "action")
	if u == "" && action == "" {
		return toolpkg.ToolResult{Error: "url or action ('back'|'forward'|'reload') is required"}
	}
	if err := t.server.preview.navigateTab(tab, u, action); err != nil {
		return toolpkg.ToolResult{Error: "preview navigate failed: " + err.Error()}
	}
	if action == "" && u != "" {
		if rerr := t.server.enforceLoopbackLanding(t.threadID, tab, u); rerr != nil {
			return toolpkg.ToolResult{Error: rerr.Error()}
		}
	}
	return jsonToolOutput(tab.summary())
}

// --- preview_snapshot -------------------------------------------------------

type previewSnapshotTool struct {
	server   *Server
	threadID string
}

func (t *previewSnapshotTool) Name() string { return previewSnapshotToolName }
func (t *previewSnapshotTool) Description() string {
	return "Inspect the current page in a collaborative browser tab (read-only; works even while human has control). Returns URL, title, visible text, up to 200 interactive elements with deterministic ref locators ('e1', 'e2', ...), optional console/network diagnostics (includeDiagnostics=true), and optional saved PNG screenshot (screenshot=true)."
}
func (t *previewSnapshotTool) Parameters() map[string]string { return map[string]string{} }
func (t *previewSnapshotTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	includeDiags := parseOptionalBool(args, false, "includeDiagnostics", "include_diagnostics")
	saveShot := parseOptionalBool(args, false, "screenshot", "saveScreenshot", "save_screenshot")
	res, err := t.server.preview.snapshotTab(tab, includeDiags, saveShot)
	if err != nil {
		return toolpkg.ToolResult{Error: "preview snapshot failed: " + err.Error()}
	}
	return jsonToolOutput(res)
}

// --- preview_click ----------------------------------------------------------

type previewClickTool struct {
	server   *Server
	threadID string
}

func (t *previewClickTool) Name() string { return previewClickToolName }
func (t *previewClickTool) Description() string {
	return "Click an element in a collaborative browser tab by snapshot ref (e.g. 'e1'), CSS selector, or viewport coordinates (x, y). Optional args: tabId, ref, selector, x, y, button ('left'|'right'|'middle'), clickCount."
}
func (t *previewClickTool) Parameters() map[string]string { return map[string]string{} }
func (t *previewClickTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	ref := parseOptionalString(args, "ref")
	selector := parseOptionalString(args, "selector")
	x, hasX := parseOptionalFloat(args, "x")
	y, hasY := parseOptionalFloat(args, "y")

	ctx, cancel := context.WithTimeout(tab.ctx, 15*time.Second)
	defer cancel()

	if ref != "" || selector != "" {
		sel, serr := tab.resolveSelector(ref, selector)
		if serr != nil {
			return toolpkg.ToolResult{Error: serr.Error()}
		}
		if err := chromedp.Run(ctx, chromedp.ScrollIntoView(sel, chromedp.ByQuery), chromedp.Click(sel, chromedp.ByQuery)); err != nil {
			return toolpkg.ToolResult{Error: "preview click failed: " + err.Error()}
		}
	} else if hasX && hasY {
		btn := mouseButtonFromString(parseOptionalString(args, "button"))
		cc, _ := parseOptionalInt64(args, "clickCount", "click_count")
		if cc <= 0 {
			cc = 1
		}
		if err := chromedp.Run(ctx,
			input.DispatchMouseEvent(input.MouseMoved, x, y),
			input.DispatchMouseEvent(input.MousePressed, x, y).WithButton(btn).WithClickCount(cc),
			input.DispatchMouseEvent(input.MouseReleased, x, y).WithButton(btn).WithClickCount(cc),
		); err != nil {
			return toolpkg.ToolResult{Error: "preview click failed: " + err.Error()}
		}
	} else {
		return toolpkg.ToolResult{Error: "provide ref, selector, or x and y coordinates"}
	}
	t.server.preview.refreshTabMeta(tab)
	tab.broadcastState()
	return jsonToolOutput(map[string]any{"ok": true, "tab": tab.summary()})
}

// --- preview_type -----------------------------------------------------------

type previewTypeTool struct {
	server   *Server
	threadID string
}

func (t *previewTypeTool) Name() string { return previewTypeToolName }
func (t *previewTypeTool) Description() string {
	return "Type text into an input/textarea/contenteditable element in a collaborative browser tab by snapshot ref or CSS selector. Optional args: tabId, ref, selector, clear (boolean, default true), submit (boolean, presses Enter after typing)."
}
func (t *previewTypeTool) Parameters() map[string]string {
	return map[string]string{
		"text": "Text to type into the element",
	}
}
func (t *previewTypeTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	text, _ := args["text"].(string)
	ref := parseOptionalString(args, "ref")
	selector := parseOptionalString(args, "selector")
	clearFirst := parseOptionalBool(args, true, "clear")
	submit := parseOptionalBool(args, false, "submit")

	sel, serr := tab.resolveSelector(ref, selector)
	if serr != nil {
		return toolpkg.ToolResult{Error: serr.Error()}
	}
	ctx, cancel := context.WithTimeout(tab.ctx, 15*time.Second)
	defer cancel()

	actions := []chromedp.Action{
		chromedp.ScrollIntoView(sel, chromedp.ByQuery),
		chromedp.Click(sel, chromedp.ByQuery),
	}
	if clearFirst {
		clearJS := fmt.Sprintf(`(function(){
			var el = document.querySelector(%q);
			if (!el) return;
			el.focus();
			if ('value' in el) {
				var proto = Object.getPrototypeOf(el);
				var desc = proto && Object.getOwnPropertyDescriptor(proto, 'value');
				if (desc && desc.set) desc.set.call(el, ''); else el.value = '';
				el.dispatchEvent(new Event('input', {bubbles:true}));
			} else if (el.isContentEditable) {
				el.textContent = '';
			}
		})()`, sel)
		actions = append(actions, chromedp.Evaluate(clearJS, nil))
	}
	if text != "" {
		actions = append(actions, chromedp.SendKeys(sel, text, chromedp.ByQuery))
	}
	if submit {
		actions = append(actions, chromedp.SendKeys(sel, "\r", chromedp.ByQuery))
	}
	if err := chromedp.Run(ctx, actions...); err != nil {
		return toolpkg.ToolResult{Error: "preview type failed: " + err.Error()}
	}
	t.server.preview.refreshTabMeta(tab)
	tab.broadcastState()
	return jsonToolOutput(map[string]any{"ok": true, "tab": tab.summary()})
}

// --- preview_hover ----------------------------------------------------------

type previewHoverTool struct {
	server   *Server
	threadID string
}

func (t *previewHoverTool) Name() string { return previewHoverToolName }
func (t *previewHoverTool) Description() string {
	return "Move the mouse cursor over an element (by ref or selector) or coordinates (x, y) in a collaborative browser tab."
}
func (t *previewHoverTool) Parameters() map[string]string { return map[string]string{} }
func (t *previewHoverTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	ref := parseOptionalString(args, "ref")
	selector := parseOptionalString(args, "selector")
	x, hasX := parseOptionalFloat(args, "x")
	y, hasY := parseOptionalFloat(args, "y")

	ctx, cancel := context.WithTimeout(tab.ctx, 10*time.Second)
	defer cancel()

	if ref != "" || selector != "" {
		sel, serr := tab.resolveSelector(ref, selector)
		if serr != nil {
			return toolpkg.ToolResult{Error: serr.Error()}
		}
		var posJSON string
		js := fmt.Sprintf(`(function(){ var el = document.querySelector(%q); if (!el) return ""; el.scrollIntoView({block:"center"}); var r = el.getBoundingClientRect(); return JSON.stringify({x: r.left + r.width/2, y: r.top + r.height/2}); })()`, sel)
		if err := chromedp.Run(ctx, chromedp.Evaluate(js, &posJSON)); err != nil || posJSON == "" {
			return toolpkg.ToolResult{Error: "preview hover: element not found for " + sel}
		}
		var pt struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		}
		_ = json.Unmarshal([]byte(posJSON), &pt)
		x, y = pt.X, pt.Y
	} else if !hasX || !hasY {
		return toolpkg.ToolResult{Error: "provide ref, selector, or x and y coordinates"}
	}
	if err := chromedp.Run(ctx, input.DispatchMouseEvent(input.MouseMoved, x, y)); err != nil {
		return toolpkg.ToolResult{Error: "preview hover failed: " + err.Error()}
	}
	return jsonToolOutput(map[string]any{"ok": true, "x": x, "y": y})
}

// --- preview_press ----------------------------------------------------------

type previewPressTool struct {
	server   *Server
	threadID string
}

func (t *previewPressTool) Name() string { return previewPressToolName }
func (t *previewPressTool) Description() string {
	return "Press a keyboard key or shortcut chord (e.g. 'Enter', 'Escape', 'Tab', 'ArrowDown', 'Control+k', 'Meta+a') in a collaborative browser tab."
}
func (t *previewPressTool) Parameters() map[string]string {
	return map[string]string{
		"key": "Key or modifier chord (e.g. 'Enter', 'Escape', 'Control+k')",
	}
}
func (t *previewPressTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	rawKey := parseOptionalString(args, "key")
	if rawKey == "" {
		return toolpkg.ToolResult{Error: "key is required"}
	}
	parts := strings.Split(rawKey, "+")
	var mods input.Modifier
	baseKey := rawKey
	if len(parts) > 1 {
		baseKey = strings.TrimSpace(parts[len(parts)-1])
		for _, m := range parts[:len(parts)-1] {
			switch strings.ToLower(strings.TrimSpace(m)) {
			case "alt":
				mods |= input.ModifierAlt
			case "ctrl", "control":
				mods |= input.ModifierCtrl
			case "meta", "cmd", "command":
				mods |= input.ModifierMeta
			case "shift":
				mods |= input.ModifierShift
			}
		}
	}
	vk := virtualKeyCodeFor(baseKey)
	text := ""
	if len(baseKey) == 1 && mods&(input.ModifierCtrl|input.ModifierMeta|input.ModifierAlt) == 0 {
		text = baseKey
	} else if baseKey == "Enter" {
		text = "\r"
	}

	ctx, cancel := context.WithTimeout(tab.ctx, 10*time.Second)
	defer cancel()
	down := input.DispatchKeyEvent(input.KeyDown).
		WithKey(baseKey).
		WithModifiers(mods).
		WithWindowsVirtualKeyCode(vk).
		WithNativeVirtualKeyCode(vk)
	if text != "" {
		down = down.WithText(text).WithUnmodifiedText(text)
	}
	up := input.DispatchKeyEvent(input.KeyUp).
		WithKey(baseKey).
		WithModifiers(mods).
		WithWindowsVirtualKeyCode(vk).
		WithNativeVirtualKeyCode(vk)
	if err := chromedp.Run(ctx, down, up); err != nil {
		return toolpkg.ToolResult{Error: "preview press failed: " + err.Error()}
	}
	t.server.preview.refreshTabMeta(tab)
	tab.broadcastState()
	return jsonToolOutput(map[string]any{"ok": true, "key": rawKey, "tab": tab.summary()})
}

func virtualKeyCodeFor(key string) int64 {
	switch key {
	case "Backspace":
		return 8
	case "Tab":
		return 9
	case "Enter":
		return 13
	case "Escape":
		return 27
	case "Space", " ":
		return 32
	case "PageUp":
		return 33
	case "PageDown":
		return 34
	case "End":
		return 35
	case "Home":
		return 36
	case "ArrowLeft":
		return 37
	case "ArrowUp":
		return 38
	case "ArrowRight":
		return 39
	case "ArrowDown":
		return 40
	case "Delete":
		return 46
	}
	if len(key) == 1 {
		ch := key[0]
		if ch >= 'a' && ch <= 'z' {
			return int64(ch - 'a' + 'A')
		}
		return int64(ch)
	}
	return 0
}

// --- preview_scroll ---------------------------------------------------------

type previewScrollTool struct {
	server   *Server
	threadID string
}

func (t *previewScrollTool) Name() string { return previewScrollToolName }
func (t *previewScrollTool) Description() string {
	return "Scroll the page or a scrollable element in a collaborative browser tab. Optional args: tabId, direction ('down'|'up'|'top'|'bottom'), deltaX, deltaY, ref, selector."
}
func (t *previewScrollTool) Parameters() map[string]string { return map[string]string{} }
func (t *previewScrollTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	dir := strings.ToLower(parseOptionalString(args, "direction"))
	dx, _ := parseOptionalFloat(args, "deltaX", "delta_x")
	dy, hasDY := parseOptionalFloat(args, "deltaY", "delta_y")
	if !hasDY {
		switch dir {
		case "up":
			dy = -500
		case "down", "":
			dy = 500
		}
	}
	ref := parseOptionalString(args, "ref")
	selector := parseOptionalString(args, "selector")

	ctx, cancel := context.WithTimeout(tab.ctx, 10*time.Second)
	defer cancel()

	var js string
	if ref != "" || selector != "" {
		sel, serr := tab.resolveSelector(ref, selector)
		if serr != nil {
			return toolpkg.ToolResult{Error: serr.Error()}
		}
		switch dir {
		case "top":
			js = fmt.Sprintf(`(function(){ var el = document.querySelector(%q); if (el) el.scrollTop = 0; })()`, sel)
		case "bottom":
			js = fmt.Sprintf(`(function(){ var el = document.querySelector(%q); if (el) el.scrollTop = el.scrollHeight; })()`, sel)
		default:
			js = fmt.Sprintf(`(function(){ var el = document.querySelector(%q); if (el) el.scrollBy(%f, %f); })()`, sel, dx, dy)
		}
	} else {
		switch dir {
		case "top":
			js = `window.scrollTo(0, 0)`
		case "bottom":
			js = `window.scrollTo(0, document.body.scrollHeight)`
		default:
			js = fmt.Sprintf(`window.scrollBy(%f, %f)`, dx, dy)
		}
	}
	if err := chromedp.Run(ctx, chromedp.Evaluate(js, nil)); err != nil {
		return toolpkg.ToolResult{Error: "preview scroll failed: " + err.Error()}
	}
	return jsonToolOutput(map[string]any{"ok": true, "direction": dir, "delta_x": dx, "delta_y": dy})
}

// --- preview_select ---------------------------------------------------------

type previewSelectTool struct {
	server   *Server
	threadID string
}

func (t *previewSelectTool) Name() string { return previewSelectToolName }
func (t *previewSelectTool) Description() string {
	return "Select an option in a <select> element by value or visible label. Args: ref or selector, value or label, optional tabId."
}
func (t *previewSelectTool) Parameters() map[string]string { return map[string]string{} }
func (t *previewSelectTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	ref := parseOptionalString(args, "ref")
	selector := parseOptionalString(args, "selector")
	sel, serr := tab.resolveSelector(ref, selector)
	if serr != nil {
		return toolpkg.ToolResult{Error: serr.Error()}
	}
	val := parseOptionalString(args, "value")
	label := parseOptionalString(args, "label")
	if val == "" && label == "" {
		return toolpkg.ToolResult{Error: "value or label is required"}
	}
	ctx, cancel := context.WithTimeout(tab.ctx, 10*time.Second)
	defer cancel()
	js := fmt.Sprintf(`(function(){
		var el = document.querySelector(%q);
		if (!el) return JSON.stringify({error: "select element not found"});
		var wantVal = %q, wantLabel = %q;
		var opts = Array.from(el.options || []);
		var match = opts.find(function(o){ return (wantVal && o.value === wantVal) || (wantLabel && o.text.trim() === wantLabel); });
		if (!match) return JSON.stringify({error: "matching option not found"});
		el.value = match.value;
		el.dispatchEvent(new Event('input', {bubbles:true}));
		el.dispatchEvent(new Event('change', {bubbles:true}));
		return JSON.stringify({ok: true, value: match.value, label: match.text.trim()});
	})()`, sel, val, label)
	var out string
	if err := chromedp.Run(ctx, chromedp.Evaluate(js, &out)); err != nil {
		return toolpkg.ToolResult{Error: "preview select failed: " + err.Error()}
	}
	var parsed map[string]any
	if json.Unmarshal([]byte(out), &parsed) == nil {
		if msg, ok := parsed["error"].(string); ok && msg != "" {
			return toolpkg.ToolResult{Error: msg}
		}
	}
	return toolpkg.ToolResult{Output: out}
}

// --- preview_evaluate -------------------------------------------------------

type previewEvaluateTool struct {
	server   *Server
	threadID string
}

func (t *previewEvaluateTool) Name() string { return previewEvaluateToolName }
func (t *previewEvaluateTool) Description() string {
	return "Evaluate a JavaScript expression in the collaborative browser tab and return its JSON-serialized value."
}
func (t *previewEvaluateTool) Parameters() map[string]string {
	return map[string]string{
		"expression": "JavaScript expression to evaluate in the page context",
	}
}
func (t *previewEvaluateTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	expr := parseOptionalString(args, "expression")
	if expr == "" {
		return toolpkg.ToolResult{Error: "expression is required"}
	}
	ctx, cancel := context.WithTimeout(tab.ctx, 15*time.Second)
	defer cancel()
	var val interface{}
	if err := chromedp.Run(ctx, chromedp.Evaluate(expr, &val, func(p *runtime.EvaluateParams) *runtime.EvaluateParams {
		return p.WithAwaitPromise(true)
	})); err != nil {
		return toolpkg.ToolResult{Error: "preview evaluate failed: " + err.Error()}
	}
	t.server.preview.refreshTabMeta(tab)
	return jsonToolOutput(map[string]any{
		"value": val,
		"url":   tab.summary().URL,
	})
}

// --- preview_wait_for -------------------------------------------------------

type previewWaitForTool struct {
	server   *Server
	threadID string
}

func (t *previewWaitForTool) Name() string { return previewWaitForToolName }
func (t *previewWaitForTool) Description() string {
	return "Wait for a page condition in a collaborative browser tab (read-only). Optional args: tabId, text (substring in document.body.innerText), selector (CSS selector present), urlContains (substring in location.href), ms (fixed sleep up to 10000ms), timeoutMs (default 10000, max 30000)."
}
func (t *previewWaitForTool) Parameters() map[string]string { return map[string]string{} }
func (t *previewWaitForTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	wantText := parseOptionalString(args, "text")
	wantSel := parseOptionalString(args, "selector")
	wantURL := parseOptionalString(args, "urlContains", "url_contains")
	ms, _ := parseOptionalInt64(args, "ms")
	timeoutMs, _ := parseOptionalInt64(args, "timeoutMs", "timeout_ms")
	if timeoutMs <= 0 {
		timeoutMs = 10000
	}
	if timeoutMs > 30000 {
		timeoutMs = 30000
	}
	if ms > 0 && wantText == "" && wantSel == "" && wantURL == "" {
		if ms > 10000 {
			ms = 10000
		}
		time.Sleep(time.Duration(ms) * time.Millisecond)
		t.server.preview.refreshTabMeta(tab)
		return jsonToolOutput(map[string]any{"ok": true, "waited_ms": ms, "tab": tab.summary()})
	}
	if wantText == "" && wantSel == "" && wantURL == "" {
		return toolpkg.ToolResult{Error: "provide at least one of text, selector, urlContains, or ms"}
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	js := fmt.Sprintf(`(function(){
		var wantText = %q, wantSel = %q, wantURL = %q;
		if (wantURL && location.href.indexOf(wantURL) === -1) return false;
		if (wantSel && !document.querySelector(wantSel)) return false;
		if (wantText && (!document.body || document.body.innerText.indexOf(wantText) === -1)) return false;
		return true;
	})()`, wantText, wantSel, wantURL)

	for {
		var matched bool
		pctx, cancel := context.WithTimeout(tab.ctx, 3*time.Second)
		err := chromedp.Run(pctx, chromedp.Evaluate(js, &matched))
		cancel()
		if err == nil && matched {
			t.server.preview.refreshTabMeta(tab)
			return jsonToolOutput(map[string]any{"ok": true, "matched": true, "tab": tab.summary()})
		}
		if time.Now().After(deadline) {
			return toolpkg.ToolResult{Error: fmt.Sprintf("preview_wait_for timed out after %dms", timeoutMs)}
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// --- preview_resize ---------------------------------------------------------

type previewResizeTool struct {
	server   *Server
	threadID string
}

func (t *previewResizeTool) Name() string { return previewResizeToolName }
func (t *previewResizeTool) Description() string {
	return "Resize the collaborative browser tab viewport (width and height in CSS pixels, clamped to 320..2560)."
}
func (t *previewResizeTool) Parameters() map[string]string {
	return map[string]string{
		"width":  "Viewport width in CSS pixels",
		"height": "Viewport height in CSS pixels",
	}
}
func (t *previewResizeTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	w, _ := parseOptionalInt64(args, "width")
	h, _ := parseOptionalInt64(args, "height")
	if w <= 0 || h <= 0 {
		return toolpkg.ToolResult{Error: "positive width and height are required"}
	}
	if err := t.server.preview.resizeTab(tab, int(w), int(h)); err != nil {
		return toolpkg.ToolResult{Error: "preview resize failed: " + err.Error()}
	}
	return jsonToolOutput(tab.summary())
}

// --- preview_set_appearance -------------------------------------------------

type previewSetAppearanceTool struct {
	server   *Server
	threadID string
}

func (t *previewSetAppearanceTool) Name() string { return previewSetAppearanceToolName }
func (t *previewSetAppearanceTool) Description() string {
	return "Set the emulated prefers-color-scheme ('light' or 'dark') on a collaborative browser tab."
}
func (t *previewSetAppearanceTool) Parameters() map[string]string {
	return map[string]string{
		"appearance": "Color scheme: 'light' or 'dark'",
	}
}
func (t *previewSetAppearanceTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	ap := parseOptionalString(args, "appearance", "colorScheme", "color_scheme")
	if err := t.server.preview.setAppearance(tab, ap); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(tab.summary())
}

// --- preview_dialog ---------------------------------------------------------

type previewDialogTool struct {
	server   *Server
	threadID string
}

func (t *previewDialogTool) Name() string { return previewDialogToolName }
func (t *previewDialogTool) Description() string {
	return "Accept or dismiss a pending JavaScript dialog (alert, confirm, prompt) in a collaborative browser tab. Args: action ('accept' or 'dismiss'), optional promptText, optional tabId."
}
func (t *previewDialogTool) Parameters() map[string]string {
	return map[string]string{
		"action": "Action: 'accept' or 'dismiss'",
	}
}
func (t *previewDialogTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	tabID := parseOptionalString(args, "tabId", "tab_id")
	tab, err := t.server.preview.resolveTab(t.threadID, tabID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if err := tab.checkAgentControl(); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	action := parseOptionalString(args, "action")
	promptText := parseOptionalString(args, "promptText", "prompt_text")
	if err := t.server.preview.handleDialog(tab, action, promptText); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(tab.summary())
}

// enforceLoopbackLanding guards against redirect/DNS TOCTOU (e.g. a loopback
// URL issuing a 302 to 169.254.169.254 or an external host under standard or
// managed mode where only loopback was tierFree).
func (s *Server) enforceLoopbackLanding(threadID string, tab *previewTab, requestedURL string) error {
	th, ok := s.store.GetThread(threadID)
	if !ok || th.AccessMode == modeUnmanaged {
		return nil
	}
	if !isLoopbackPreviewURL(requestedURL) {
		return nil // external URL was already explicitly approved via tierHeld
	}
	landed := tab.summary().URL
	if landed == "" || landed == "about:blank" || isLoopbackPreviewURL(landed) {
		return nil
	}
	_ = s.preview.navigateTab(tab, "about:blank", "")
	return fmt.Errorf("redirect from loopback URL %q to non-loopback host %q blocked in %s mode (open or navigate the external URL explicitly for operator approval)", requestedURL, landed, th.AccessMode)
}
