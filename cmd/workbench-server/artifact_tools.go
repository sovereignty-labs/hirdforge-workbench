package main

// P15 (D45) — Agent tools for visual artifacts:
//   - html_preview (available to both depth-0 and child sessions)
//   - html_render  (depth-0 only)
// Both are tierFree in every policy mode (spec §5, §7.4).

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	htmlPreviewToolName = "html_preview"
	htmlRenderToolName  = "html_render"
)

// --- html_preview ------------------------------------------------------------

type htmlPreviewTool struct {
	server   *Server
	threadID string
	ctx      context.Context
}

var _ toolpkg.Tool = (*htmlPreviewTool)(nil)

func (t *htmlPreviewTool) Name() string { return htmlPreviewToolName }

func (t *htmlPreviewTool) Description() string {
	return "Render a self-contained HTML page (chart, diagram, table, mockup) in headless Chromium and return the rendered PNG screenshot (inline as an image block and saved at screenshotPath), measured contentHeight, and console output. Use this to inspect visual layout before publishing with html_render."
}

func (t *htmlPreviewTool) Parameters() map[string]string {
	return map[string]string{
		"html":       "Complete self-contained HTML document with inline <style> and <script> (1..512000 bytes). Uses Hirdforge DESIGN.md CSS variables (--ground, --surface, --text, --accent, --good, --warn, --crit) and T3 aliases (--background, --foreground, --card, --chart-1..6).",
		"width":      "Optional viewport width in CSS pixels (240..1600, default 728).",
		"appearance": "Optional preview theme: 'dark' (default) or 'light'.",
	}
}

func (t *htmlPreviewTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	rawHTML := strings.TrimSpace(argStrAny(args, "html"))
	if rawHTML == "" {
		return toolpkg.ToolResult{Error: "html is required"}
	}
	width, err := parseOptionalIntArg(args["width"])
	if err != nil {
		return toolpkg.ToolResult{Error: "invalid width: " + err.Error()}
	}
	appearance := strings.TrimSpace(argStrAny(args, "appearance"))

	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := t.server.renderHTMLPreview(ctx, t.threadID, rawHTML, width, appearance)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	raw, _ := json.Marshal(res)
	return toolpkg.ToolResult{Output: string(raw)}
}

// --- html_render -------------------------------------------------------------

type htmlRenderTool struct {
	server    *Server
	threadID  string
	turnID    string
	sessionID string
	ctx       context.Context
}

var _ toolpkg.Tool = (*htmlRenderTool)(nil)

func (t *htmlRenderTool) Name() string { return htmlRenderToolName }

func (t *htmlRenderTool) Description() string {
	return "Publish a self-contained HTML visual artifact inline above your reply (chart, diagram, table, dashboard). Check layout first with html_preview, then pass its contentHeight (80..2000) as height."
}

func (t *htmlRenderTool) Parameters() map[string]string {
	return map[string]string{
		"title":  "Short human-readable title for the visual artifact (1..200 chars).",
		"html":   "Complete self-contained HTML document (1..512000 bytes, strict offline CSP).",
		"height": "Frame height in CSS pixels (80..2000; typically html_preview's contentHeight).",
	}
}

func (t *htmlRenderTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	title := strings.TrimSpace(argStrAny(args, "title"))
	rawHTML := strings.TrimSpace(argStrAny(args, "html"))
	if title == "" {
		return toolpkg.ToolResult{Error: "title is required"}
	}
	if rawHTML == "" {
		return toolpkg.ToolResult{Error: "html is required"}
	}
	height, err := parseOptionalIntArg(args["height"])
	if err != nil || height == 0 {
		return toolpkg.ToolResult{Error: fmt.Sprintf("height is required (integer %d..%d)", artifactMinHeight, artifactMaxHeight)}
	}
	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := t.server.publishVisualArtifact(ctx, t.threadID, t.turnID, t.sessionID, title, rawHTML, height)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	raw, _ := json.Marshal(res)
	return toolpkg.ToolResult{Output: string(raw)}
}

func parseOptionalIntArg(v interface{}) (int, error) {
	if v == nil {
		return 0, nil
	}
	switch x := v.(type) {
	case int:
		return x, nil
	case int64:
		return int(x), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x {
			return 0, fmt.Errorf("expected integer, got %v", x)
		}
		return int(x), nil
	case json.Number:
		n, err := x.Int64()
		return int(n), err
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, nil
		}
		return strconv.Atoi(s)
	default:
		return 0, fmt.Errorf("expected integer, got %T", v)
	}
}
