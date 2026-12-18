package main

// P15 (D45) — Visual Artifacts HTML preparation, DESIGN.md theme & palette
// contract, retired-palette scan, strict offline CSP, and workspace-confined
// local image inlining.

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	// D45 §7.3 caps.
	artifactMaxInputBytes  = 512_000 // 512 KiB raw HTML before local image inlining
	artifactMaxOutputBytes = 8 << 20 // 8 MiB after local image inlining
	artifactMaxImageBytes  = 4 << 20 // 4 MiB per local image (§3.2)
	artifactMaxPerTurn     = 5       // max html_render artifacts per turn (§7.3)
	artifactMinHeight      = 80      // CSS px (§1.1, §7.3)
	artifactMaxHeight      = 2000    // CSS px (§1.1, §7.3)
	previewMinWidth        = 240     // CSS px (§1.1)
	previewMaxWidth        = 1600    // CSS px (§1.1)
	previewDefaultWidth    = 728     // CSS px (§1.1)
	previewMaxRetention    = 20      // ephemeral preview PNGs per thread (§7.6)
	artifactTitleMaxChars  = 200     // (§1.1)
)

// artifactCSP enforces D45 §7.1: strict offline / self-contained by default.
// Zero external network requests, zero form submission, zero framing outside
// the workbench's srcdoc sandbox.
const artifactCSP = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; connect-src 'none'; form-action 'none'; frame-ancestors 'none'"

// retiredPaletteHex lists the retired copper-ember palette hex codes from
// the house DESIGN.md §"Retired — hard fail if present". Per D45
// §7.5, matches are surfaced as tool warnings so the agent fixes them before
// publishing (without hard-rejecting intentional before/after comparisons).
var retiredPaletteHex = []string{
	"#B25E36",
	"#D08453",
	"#F1F1F4",
	"#141319",
	"#FBFBFC",
	"#1B1A21",
	"#EAEAEF",
	"#232128",
	"#DEDCE4",
	"#332F3B",
}

var allowedArtifactImageExt = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
	".svg":  "image/svg+xml",
}

// artifactBaseStylesheet implements D45 §2:
//   - the house DESIGN.md verbatim tokens for light and dark (home skin)
//   - design-system semantic token aliases mapped onto the house palette (zero copper-ember)
//   - Borderless transparent inline frame default for html_render, with
//     html[data-workbench-preview="1"] using var(--ground) so Chromium PNG
//     screenshots match the exact light/dark workbench ground.
const artifactBaseStylesheet = `<style data-workbench-theme>
:root,
:root[data-theme="light"] {
  color-scheme: light;
  --ground: #EDF4F1;
  --surface: #FAFCFB;
  --surface-2: #E1EDE9;
  --line: #CFDFDA;
  --line-soft: #DEEAE6;
  --text: #0F201B;
  --text-2: #495C57;
  --text-3: #7B8F89;
  --accent: #0E9E72;
  --accent-2: #12B482;
  --accent-ink: #ffffff;
  --good: #0E9E72;
  --good-bg: rgba(14, 158, 114, 0.13);
  --warn: #D06A34;
  --warn-bg: rgba(208, 106, 52, 0.14);
  --crit: #C64040;
  --crit-bg: rgba(198, 64, 64, 0.12);
  --chart-1: #0E9E72;
  --chart-2: #1D7E96;
  --chart-3: #D06A34;
  --chart-4: #3D6BB3;
  --chart-5: #4A9072;
  --chart-6: #C64040;
}

@media (prefers-color-scheme: dark) {
  :root:not([data-theme="light"]) {
    color-scheme: dark;
    --ground: #0E1417;
    --surface: #141D20;
    --surface-2: #1B2629;
    --line: #273A3B;
    --line-soft: #1E2B2D;
    --text: #E6F1EE;
    --text-2: #98ADA8;
    --text-3: #5E726D;
    --accent: #31E0A3;
    --accent-2: #5BEFBE;
    --accent-ink: #04231A;
    --good: #31E0A3;
    --good-bg: rgba(49, 224, 163, 0.13);
    --warn: #FF8B5A;
    --warn-bg: rgba(255, 139, 90, 0.15);
    --crit: #FF6B6B;
    --crit-bg: rgba(255, 107, 107, 0.12);
    --chart-1: #31E0A3;
    --chart-2: #4DC4D8;
    --chart-3: #FF8B5A;
    --chart-4: #79A8F7;
    --chart-5: #A3D9A5;
    --chart-6: #FF6B6B;
  }
}

:root[data-theme="dark"] {
  color-scheme: dark;
  --ground: #0E1417;
  --surface: #141D20;
  --surface-2: #1B2629;
  --line: #273A3B;
  --line-soft: #1E2B2D;
  --text: #E6F1EE;
  --text-2: #98ADA8;
  --text-3: #5E726D;
  --accent: #31E0A3;
  --accent-2: #5BEFBE;
  --accent-ink: #04231A;
  --good: #31E0A3;
  --good-bg: rgba(49, 224, 163, 0.13);
  --warn: #FF8B5A;
  --warn-bg: rgba(255, 139, 90, 0.15);
  --crit: #FF6B6B;
  --crit-bg: rgba(255, 107, 107, 0.12);
  --chart-1: #31E0A3;
  --chart-2: #4DC4D8;
  --chart-3: #FF8B5A;
  --chart-4: #79A8F7;
  --chart-5: #A3D9A5;
  --chart-6: #FF6B6B;
}

:root {
  --background: var(--ground);
  --foreground: var(--text);
  --card: var(--surface);
  --muted: var(--surface-2);
  --muted-foreground: var(--text-2);
  --border: var(--line);
  --primary: var(--accent);
  --primary-foreground: var(--accent-ink);
  --success: var(--good);
  --warning: var(--warn);
  --destructive: var(--crit);
  --radius: 8px;
  --font-sans: ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
  --font-mono: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
}

*, *::before, *::after { box-sizing: border-box; }
html { background: transparent; color: var(--text); font-family: var(--font-sans); }
html[data-workbench-preview="1"] { background: var(--ground); }
body { margin: 0; background: transparent; color: var(--text); font-family: var(--font-sans); }
</style>`

// artifactThemeSyncScript listens for postMessage({type:"workbench:theme", theme:"dark"|"light"})
// from the Workbench UI so toggling theme flips artifacts live without reload (§2).
//
// It also hosts the Design Studio click-to-pin bridge. The parent toggles it with
// postMessage({type:"workbench:pin-mode", enabled:boolean}) (honoured only from
// window.parent). While enabled, hovering outlines the element under the cursor
// (a transient fixed overlay + a transient <style>, both removed on disable, so
// the artifact's own DOM and layout are never mutated) and a capture-phase click
// is swallowed and reported to the parent as
// {type:"workbench:pin-click", selector, tag, text, xPct, yPct, vxPct, vyPct, rect}.
// The iframe is sandboxed without allow-same-origin (opaque "null" origin), so the
// reply targets "*"; the parent validates ev.source === iframe.contentWindow.
// The script performs no network access and never throws into the page.
const artifactThemeSyncScript = `<script data-workbench-theme-sync>
(function () {
  window.addEventListener("message", function (ev) {
    var d = ev && ev.data;
    if (d && d.type === "workbench:theme" && (d.theme === "dark" || d.theme === "light")) {
      document.documentElement.dataset.theme = d.theme;
    }
  });
  try {
    if (window.__workbenchPinBridge) { return; }
    window.__workbenchPinBridge = true;
    var enabled = false, styleEl = null, overlay = null;

    function esc(v) {
      v = String(v);
      try { if (window.CSS && CSS.escape) { return CSS.escape(v); } } catch (e) {}
      return v.replace(/[^a-zA-Z0-9_\-]/g, function (c) { return "\\" + c; });
    }
    function clamp(n, lo, hi) { return n < lo ? lo : (n > hi ? hi : n); }
    function pct(n, d) { return d > 0 ? Math.round(clamp(n / d * 100, 0, 100) * 100) / 100 : 0; }
    function targetOf(ev) {
      var t = ev.target;
      if (t && t.nodeType !== 1) { t = t.parentElement; }
      return (t && t !== overlay) ? t : null;
    }
    function uniqueId(el) {
      if (!el.id) { return false; }
      try { return document.querySelectorAll("#" + esc(el.id)).length === 1; } catch (e) { return false; }
    }
    function part(el) {
      var tag = el.tagName.toLowerCase();
      var cls = [];
      var list = el.classList ? el.classList : [];
      for (var i = 0; i < list.length && cls.length < 2; i++) { cls.push("." + esc(list[i])); }
      var out = tag + cls.join("");
      var p = el.parentElement;
      if (p) {
        var same = 0, idx = 0;
        for (var c = p.firstElementChild; c; c = c.nextElementSibling) {
          if (c.tagName === el.tagName) { same++; if (c === el) { idx = same; } }
        }
        if (same > 1) { out += ":nth-of-type(" + idx + ")"; }
      }
      return out;
    }
    function selectorOf(el) {
      var parts = [], cur = el;
      for (var depth = 0; cur && cur.nodeType === 1 && depth < 4; depth++) {
        if (uniqueId(cur)) { parts.unshift("#" + esc(cur.id)); break; }
        parts.unshift(part(cur));
        if (cur === document.body || cur === document.documentElement) { break; }
        cur = cur.parentElement;
      }
      return parts.join(" > ").slice(0, 240);
    }
    function textOf(el) {
      var t = el.innerText;
      if (typeof t !== "string" || !t) { t = el.textContent || ""; }
      return t.replace(/\s+/g, " ").trim().slice(0, 120);
    }
    function hideOverlay() { if (overlay) { overlay.style.display = "none"; } }
    function onMove(ev) {
      var el = targetOf(ev);
      if (!el || !overlay) { hideOverlay(); return; }
      var r = el.getBoundingClientRect();
      var s = overlay.style;
      s.display = "block";
      s.left = r.left + "px"; s.top = r.top + "px";
      s.width = r.width + "px"; s.height = r.height + "px";
    }
    function onClick(ev) {
      var el = targetOf(ev);
      ev.preventDefault();
      ev.stopPropagation();
      if (!el) { return; }
      try {
        var de = document.documentElement;
        var r = el.getBoundingClientRect();
        var sw = Math.max(de.scrollWidth, window.innerWidth || 0);
        var sh = Math.max(de.scrollHeight, window.innerHeight || 0);
        var px = (window.pageXOffset || 0) + ev.clientX;
        var py = (window.pageYOffset || 0) + ev.clientY;
        window.parent.postMessage({
          type: "workbench:pin-click",
          selector: selectorOf(el),
          tag: el.tagName.toLowerCase().slice(0, 32),
          text: textOf(el),
          xPct: pct(px, sw), yPct: pct(py, sh),
          vxPct: pct(ev.clientX, window.innerWidth), vyPct: pct(ev.clientY, window.innerHeight),
          rect: { x: Math.round(r.left), y: Math.round(r.top), width: Math.round(r.width), height: Math.round(r.height) }
        }, "*");
      } catch (e) {}
    }
    function enable() {
      if (enabled) { return; }
      enabled = true;
      styleEl = document.createElement("style");
      styleEl.setAttribute("data-workbench-pin-style", "");
      styleEl.textContent = "html, html * { cursor: crosshair !important; }";
      overlay = document.createElement("div");
      overlay.setAttribute("data-workbench-pin-overlay", "");
      overlay.style.cssText = "position:fixed;display:none;pointer-events:none;z-index:2147483647;box-sizing:border-box;margin:0;padding:0;outline:2px dashed var(--warn, #FF8B5A);outline-offset:-1px;background:transparent;";
      document.documentElement.appendChild(styleEl);
      document.documentElement.appendChild(overlay);
      document.addEventListener("mousemove", onMove, true);
      document.addEventListener("mouseleave", hideOverlay, true);
      document.addEventListener("scroll", hideOverlay, true);
      document.addEventListener("click", onClick, true);
    }
    function disable() {
      if (!enabled) { return; }
      enabled = false;
      document.removeEventListener("mousemove", onMove, true);
      document.removeEventListener("mouseleave", hideOverlay, true);
      document.removeEventListener("scroll", hideOverlay, true);
      document.removeEventListener("click", onClick, true);
      if (styleEl && styleEl.parentNode) { styleEl.parentNode.removeChild(styleEl); }
      if (overlay && overlay.parentNode) { overlay.parentNode.removeChild(overlay); }
      styleEl = null; overlay = null;
    }
    window.addEventListener("message", function (ev) {
      try {
        if (!ev || ev.source !== window.parent) { return; }
        var d = ev.data;
        if (d && d.type === "workbench:pin-mode") {
          if (d.enabled === true) { enable(); } else { disable(); }
        }
      } catch (e) {}
    });
  } catch (e) {}
})();
</script>`

// detectRetiredPalette returns warnings for any retired copper-ember hex codes
// from DESIGN.md found in rawHTML (case-insensitive, deduplicated, sorted).
func detectRetiredPalette(rawHTML string) []string {
	upper := strings.ToUpper(rawHTML)
	var hits []string
	for _, hexCode := range retiredPaletteHex {
		if strings.Contains(upper, hexCode) {
			hits = append(hits, hexCode)
		}
	}
	if len(hits) == 0 {
		return nil
	}
	sort.Strings(hits)
	return []string{
		fmt.Sprintf("retired copper-ember palette hex detected (%s): use Hirdforge DESIGN.md CSS variables (--ground, --surface, --accent, --good, --warn, --crit) instead", strings.Join(hits, ", ")),
	}
}

var (
	// Matches HTML src="..." / src='...' and SVG <image href/xlink:href>.
	reAttrSrc = regexp.MustCompile(`(?i)\b(src|xlink:href)\s*=\s*(?:"([^"]+)"|'([^']+)')`)
	// Matches SVG <image ... href="..."> specifically (never <a href="...">).
	reSVGImageHref = regexp.MustCompile(`(?i)(<image\b[^>]*?\bhref\s*=\s*)(?:"([^"]+)"|'([^']+)')`)
	// Matches CSS url(...) with optional single or double quotes.
	reCSSURL = regexp.MustCompile(`(?i)url\(\s*(?:"([^"]+)"|'([^']+)'|([^)\s"']+))\s*\)`)

	reHeadOpen  = regexp.MustCompile(`(?i)<head\b[^>]*>`)
	reHTMLOpen  = regexp.MustCompile(`(?i)<html\b([^>]*)>`)
	reDataTheme = regexp.MustCompile(`(?i)\bdata-theme\s*=`)
)

// isLocalPathRef reports whether ref looks like a local filesystem path
// (leading "/", "~/", or "file://", excluding protocol-relative "//...").
func isLocalPathRef(ref string) bool {
	s := strings.TrimSpace(ref)
	if s == "" || strings.HasPrefix(s, "//") {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "blob:") ||
		strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "#") {
		return false
	}
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~/") || strings.HasPrefix(lower, "file://")
}

// canonicalAllowedRoots resolves all existing allowed root directories via
// filepath.EvalSymlinks so containment checks resist symlink traversal.
func canonicalAllowedRoots(roots []string) []string {
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		abs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			continue
		}
		out = append(out, resolved)
	}
	return out
}

func isWithinRoot(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// inlineOneLocalImage validates that ref resolves strictly inside allowedRoots,
// has an allowed image extension, and is <= 4 MiB, then returns a data URI.
// Any escape or unsupported file is refused loudly with an error naming ref.
func inlineOneLocalImage(ref string, resolvedRoots []string) (string, error) {
	trimmed := strings.TrimSpace(ref)
	if strings.HasPrefix(trimmed, "~/") {
		return "", errInvalid(fmt.Sprintf("local image path %q is outside thread workspace/attachments (home-relative paths are refused)", ref))
	}
	fsPath := trimmed
	if strings.HasPrefix(strings.ToLower(fsPath), "file://") {
		fsPath = fsPath[len("file://"):]
		if strings.HasPrefix(strings.ToLower(fsPath), "localhost/") {
			fsPath = fsPath[len("localhost"):]
		}
	}
	// Strip query/fragment if any (e.g. /path/img.png?v=1).
	if i := strings.IndexAny(fsPath, "?#"); i >= 0 {
		fsPath = fsPath[:i]
	}
	if !filepath.IsAbs(fsPath) {
		return "", errInvalid(fmt.Sprintf("local image path %q must be an absolute path inside thread workspace/attachments", ref))
	}
	resolved, err := filepath.EvalSymlinks(fsPath)
	if err != nil {
		return "", errInvalid(fmt.Sprintf("local image path %q could not be resolved inside thread workspace/attachments: %v", ref, err))
	}
	inside := false
	for _, root := range resolvedRoots {
		if isWithinRoot(resolved, root) {
			inside = true
			break
		}
	}
	if !inside {
		return "", errInvalid(fmt.Sprintf("local image path %q escapes thread workspace/attachments and is refused (D45 §3.2)", ref))
	}
	ext := strings.ToLower(filepath.Ext(resolved))
	mimeType, ok := allowedArtifactImageExt[ext]
	if !ok {
		return "", errInvalid(fmt.Sprintf("local image path %q has unsupported extension %q (allowed: .png, .jpg, .jpeg, .webp, .gif, .svg)", ref, ext))
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return "", errInvalid(fmt.Sprintf("local image path %q stat failed: %v", ref, err))
	}
	if !st.Mode().IsRegular() {
		return "", errInvalid(fmt.Sprintf("local image path %q is not a regular file", ref))
	}
	if st.Size() > artifactMaxImageBytes {
		return "", errInvalid(fmt.Sprintf("local image path %q is %d bytes, exceeding the 4 MiB cap", ref, st.Size()))
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return "", errInvalid(fmt.Sprintf("local image path %q read failed: %v", ref, err))
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

// inlineLocalImages rewrites permitted local image paths inside HTML attributes
// and CSS url(...) into data URIs. Any path outside allowedRoots fails loudly.
func inlineLocalImages(rawHTML string, allowedRoots []string) (string, error) {
	resolvedRoots := canonicalAllowedRoots(allowedRoots)
	cache := map[string]string{}
	resolve := func(ref string) (string, error) {
		if uri, ok := cache[ref]; ok {
			return uri, nil
		}
		uri, err := inlineOneLocalImage(ref, resolvedRoots)
		if err != nil {
			return "", err
		}
		cache[ref] = uri
		return uri, nil
	}

	var firstErr error
	replaceAttr := func(in string, re *regexp.Regexp, prefixGroup int) string {
		return re.ReplaceAllStringFunc(in, func(match string) string {
			if firstErr != nil {
				return match
			}
			subs := re.FindStringSubmatch(match)
			if len(subs) < 4 {
				return match
			}
			val := subs[2]
			quote := `"`
			if val == "" {
				val = subs[3]
				quote = `'`
			}
			if !isLocalPathRef(val) {
				return match
			}
			uri, err := resolve(val)
			if err != nil {
				firstErr = err
				return match
			}
			if prefixGroup == 0 {
				return subs[1] + "=" + quote + uri + quote
			}
			return subs[1] + quote + uri + quote
		})
	}

	out := replaceAttr(rawHTML, reAttrSrc, 0)
	if firstErr != nil {
		return "", firstErr
	}
	out = replaceAttr(out, reSVGImageHref, 1)
	if firstErr != nil {
		return "", firstErr
	}
	out = reCSSURL.ReplaceAllStringFunc(out, func(match string) string {
		if firstErr != nil {
			return match
		}
		subs := reCSSURL.FindStringSubmatch(match)
		if len(subs) < 4 {
			return match
		}
		val := subs[1]
		if val == "" {
			val = subs[2]
		}
		if val == "" {
			val = subs[3]
		}
		if !isLocalPathRef(val) {
			return match
		}
		uri, err := resolve(val)
		if err != nil {
			firstErr = err
			return match
		}
		return `url("` + uri + `")`
	})
	if firstErr != nil {
		return "", firstErr
	}
	return out, nil
}

// prepareArtifactHTML validates size caps, inlines workspace-confined local
// images, scans for retired copper-ember hex values, and injects the strict
// offline CSP, Hirdforge DESIGN.md + T3 dual-token base stylesheet, and live
// postMessage theme-sync script.
func prepareArtifactHTML(rawHTML, appearance string, allowedRoots []string, forPreview bool) (string, []string, error) {
	if strings.TrimSpace(rawHTML) == "" {
		return "", nil, errInvalid("html is required")
	}
	if len(rawHTML) > artifactMaxInputBytes {
		return "", nil, errInvalid(fmt.Sprintf("html is %d bytes, exceeding the %d-byte cap", len(rawHTML), artifactMaxInputBytes))
	}
	if appearance != "light" && appearance != "dark" {
		appearance = "dark"
	}

	warnings := detectRetiredPalette(rawHTML)
	inlined, err := inlineLocalImages(rawHTML, allowedRoots)
	if err != nil {
		return "", nil, err
	}

	cspMeta := fmt.Sprintf(`<meta http-equiv="Content-Security-Policy" content="%s">`, artifactCSP)
	injection := "\n" + cspMeta + "\n" + artifactBaseStylesheet + "\n" + artifactThemeSyncScript + "\n"

	previewAttr := ""
	if forPreview {
		previewAttr = ` data-workbench-preview="1"`
	}

	var doc string
	if loc := reHeadOpen.FindStringIndex(inlined); loc != nil {
		// Inject immediately after <head...> so author <style> overrides cleanly
		// while CSP and base tokens load first.
		doc = inlined[:loc[1]] + injection + inlined[loc[1]:]
		doc = stampHTMLAttrs(doc, appearance, forPreview)
	} else if loc := reHTMLOpen.FindStringIndex(inlined); loc != nil {
		doc = inlined[:loc[1]] + "<head>" + injection + "</head>" + inlined[loc[1]:]
		doc = stampHTMLAttrs(doc, appearance, forPreview)
	} else {
		doc = fmt.Sprintf("<!doctype html>\n<html data-theme=%q%s>\n<head>\n<meta charset=\"utf-8\">%s</head>\n<body>\n%s\n</body>\n</html>\n",
			appearance, previewAttr, injection, inlined)
	}

	if len(doc) > artifactMaxOutputBytes {
		return "", nil, errInvalid(fmt.Sprintf("prepared artifact HTML is %d bytes after image inlining, exceeding the %d-byte cap", len(doc), artifactMaxOutputBytes))
	}
	return doc, warnings, nil
}

func stampHTMLAttrs(doc, appearance string, forPreview bool) string {
	return reHTMLOpen.ReplaceAllStringFunc(doc, func(tag string) string {
		subs := reHTMLOpen.FindStringSubmatch(tag)
		attrs := ""
		if len(subs) > 1 {
			attrs = subs[1]
		}
		if !reDataTheme.MatchString(attrs) {
			attrs += fmt.Sprintf(` data-theme=%q`, appearance)
		}
		if forPreview && !strings.Contains(strings.ToLower(attrs), "data-workbench-preview") {
			attrs += ` data-workbench-preview="1"`
		}
		return "<html" + attrs + ">"
	})
}
