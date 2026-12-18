package main

// --- Task 9.9 acceptance: the tools-contract tier-table rows (§4) -----------
//
// The new rows: grep/glob/list-dir (empty-or-inside free, outside denied),
// edit (inside free-unmanaged / held-else, outside denied), http and
// browser-navigate (free in unmanaged, held otherwise), browser-snapshot (free), browser-click/type
// (free-unmanaged / held-else), and the MCP rows (free only when the server
// is allowlisted AND the mode is unmanaged; otherwise held).

import (
	"testing"

	agentpolicy "github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
)

func TestClassifierTask99ReadTools(t *testing.T) {
	const ws = "/work/wb_p1_t2"
	for _, tool := range []string{"grep", "glob", "list-dir"} {
		cases := []struct {
			args   map[string]any
			tier   string
			rule   string
			reason string
		}{
			// Empty path = the whole workspace (the tool's default) → inside.
			{map[string]any{}, tierFree, insideRule(tool), ""},
			{map[string]any{"path": ""}, tierFree, insideRule(tool), ""},
			{map[string]any{"path": "src"}, tierFree, insideRule(tool), ""},
			{map[string]any{"path": ws + "/src"}, tierFree, insideRule(tool), ""},
			// Outside the workspace → denied (mirrors read.escape).
			{map[string]any{"path": "../x"}, tierDenied, escapeRule(tool), escapeReason(tool)},
			{map[string]any{"path": "/etc/passwd"}, tierDenied, escapeRule(tool), escapeReason(tool)},
		}
		for _, c := range cases {
			tier, rule, reason := classify(modeStandard, tool, c.args, ws)
			if tier != c.tier || rule != c.rule || reason != c.reason {
				t.Errorf("%s %v = (%s,%s,%q), want (%s,%s,%q)", tool, c.args, tier, rule, reason, c.tier, c.rule, c.reason)
			}
		}
	}
}

func TestClassifierTask99Edit(t *testing.T) {
	const ws = "/work/wb_p1_t2"
	cases := []struct {
		mode   string
		args   map[string]any
		tier   string
		rule   string
		reason string
	}{
		{modeUnmanaged, map[string]any{"path": "src/a.go"}, tierFree, ruleEditInside, ""},
		{modeStandard, map[string]any{"path": "src/a.go"}, tierHeld, ruleEditInside, "file edit: src/a.go"},
		{modeManaged, map[string]any{"path": "src/a.go"}, tierHeld, ruleEditInside, "file edit: src/a.go"},
		{modeStandard, map[string]any{"path": "../x"}, tierDenied, ruleEditEscape, reasonEditEscape},
		{modeStandard, map[string]any{"path": "/etc/crontab"}, tierDenied, ruleEditEscape, reasonEditEscape},
	}
	for _, c := range cases {
		tier, rule, reason := classify(c.mode, "edit", c.args, ws)
		if tier != c.tier || rule != c.rule || reason != c.reason {
			t.Errorf("edit(%s) %v = (%s,%s,%q), want (%s,%s,%q)", c.mode, c.args, tier, rule, reason, c.tier, c.rule, c.reason)
		}
	}
}

func TestClassifierTask99NetworkAndBrowser(t *testing.T) {
	const ws = "/work/wb_p1_t2"
	cases := []struct {
		mode   string
		tool   string
		args   map[string]any
		tier   string
		rule   string
		reason string
	}{
		// http: free in unmanaged, held in standard and managed.
		{modeUnmanaged, "http", map[string]any{"url": "https://x"}, tierFree, ruleHTTPUnmanaged, ""},
		{modeStandard, "http", map[string]any{"url": "https://x"}, tierHeld, ruleHTTPExternal, reasonExecHTTP},
		{modeManaged, "http", map[string]any{"url": "https://x"}, tierHeld, ruleHTTPExternal, reasonExecHTTP},

		// browser-navigate: free in unmanaged, held otherwise.
		{modeUnmanaged, "browser-navigate", map[string]any{"url": "https://x"}, tierFree, ruleBrowserNavUnmanaged, ""},
		{modeStandard, "browser-navigate", map[string]any{"url": "https://x"}, tierHeld, ruleBrowserNav, "external network: browser navigation to https://x"},
		{modeManaged, "browser-navigate", map[string]any{"url": "https://x"}, tierHeld, ruleBrowserNav, "external network: browser navigation to https://x"},

		// browser-snapshot: free in every mode (read of the current page).
		{modeUnmanaged, "browser-snapshot", map[string]any{}, tierFree, ruleBrowserSnap, ""},
		{modeStandard, "browser-snapshot", map[string]any{}, tierFree, ruleBrowserSnap, ""},
		{modeManaged, "browser-snapshot", map[string]any{}, tierFree, ruleBrowserSnap, ""},

		// browser-click / browser-type: free in unmanaged, held otherwise.
		{modeUnmanaged, "browser-click", map[string]any{"selector": "#go"}, tierFree, ruleBrowserClick, ""},
		{modeStandard, "browser-click", map[string]any{"selector": "#go"}, tierHeld, ruleBrowserClick, "browser click: #go"},
		{modeManaged, "browser-click", map[string]any{"selector": "#go"}, tierHeld, ruleBrowserClick, "browser click: #go"},
		{modeUnmanaged, "browser-type", map[string]any{"selector": "#q", "text": "hi"}, tierFree, ruleBrowserType, ""},
		{modeStandard, "browser-type", map[string]any{"selector": "#q", "text": "hi"}, tierHeld, ruleBrowserType, "browser type: #q"},
	}
	for _, c := range cases {
		tier, rule, reason := classify(c.mode, c.tool, c.args, ws)
		if tier != c.tier || rule != c.rule || reason != c.reason {
			t.Errorf("%s(%s) %v = (%s,%s,%q), want (%s,%s,%q)", c.tool, c.mode, c.args, tier, rule, reason, c.tier, c.rule, c.reason)
		}
	}
}

// mcpPolicy builds a tieredPolicy with the given discovery result (no store:
// classifyEffect does not touch the store).
func mcpPolicy(mode string, tools map[string]string, allowed map[string]bool) *tieredPolicy {
	p := newTieredPolicy(nil, "t1", "s1", mode, "/ws", nil, nil, nil)
	p.setMCPDiscovery(tools, allowed)
	return p
}

func TestClassifierTask99MCP(t *testing.T) {
	tools := map[string]string{"remote-search": "forge-mcp", "remote-fetch": "other-mcp"}
	allowed := map[string]bool{"forge-mcp": true, "other-mcp": false}

	cases := []struct {
		mode   string
		tool   string
		tier   string
		rule   string
		reason string
	}{
		// Allowlisted server + unmanaged → free.
		{modeUnmanaged, "remote-search", tierFree, ruleMCPFree, ""},
		// Allowlisted server + standard → held (no silent free outside unmanaged).
		{modeStandard, "remote-search", tierHeld, ruleMCPHeld, "MCP tool remote-search (server forge-mcp) — operator review"},
		{modeManaged, "remote-search", tierHeld, ruleMCPHeld, "MCP tool remote-search (server forge-mcp) — operator review"},
		// Non-allowlisted server → held in every mode.
		{modeUnmanaged, "remote-fetch", tierHeld, ruleMCPHeld, "MCP tool remote-fetch (server other-mcp) — operator review"},
		{modeStandard, "remote-fetch", tierHeld, ruleMCPHeld, "MCP tool remote-fetch (server other-mcp) — operator review"},
	}
	for _, c := range cases {
		p := mcpPolicy(c.mode, tools, allowed)
		e := agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: c.tool, Args: map[string]any{}}
		tier, rule, reason := p.classifyEffect(e)
		if tier != c.tier || rule != c.rule || reason != c.reason {
			t.Errorf("mcp %s(%s) = (%s,%s,%q), want (%s,%s,%q)", c.tool, c.mode, tier, rule, reason, c.tier, c.rule, c.reason)
		}
	}

	// A non-MCP tool is unaffected by the discovery map (falls to the table).
	p := mcpPolicy(modeStandard, tools, allowed)
	e := agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "read", Args: map[string]any{"path": "a.go"}}
	if tier, rule, _ := p.classifyEffect(e); tier != tierFree || rule != ruleReadInside {
		t.Errorf("non-MCP read = (%s,%s), want free/read.inside", tier, rule)
	}
}
