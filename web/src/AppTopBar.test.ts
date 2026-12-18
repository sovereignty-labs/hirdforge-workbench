// UI Polish Wave 3B: the Unified Top App Bar + phone Bottom Tab Bar.
// Pure-Node Vitest — no DOM, no jsdom, no React render. We pin the layout
// contracts that conformance.js and the browser tests cannot see from
// source alone: the phone breakpoint gating (so [data-mode-tab] never
// duplicates in the DOM), the safe-area sizing of both bars, and the
// color/theme hygiene rules the component CSS must obey.

import { describe, expect, it } from "vitest";
import appShellCss from "./appShell.css?raw";
import appTopBarSource from "./AppTopBar.tsx?raw";
import { WORKBENCH_MODES } from "./modes";

describe("phone breakpoint gating (one bar with mode tabs, never both)", () => {
  it("gates both bars on the same <= 760px media query", () => {
    // AppTopBar renders desktop tabs only when NOT phone; MobileBottomTabs
    // renders only when phone. One constant shared by both keeps them in
    // lockstep — a drift would duplicate [data-mode-tab] in strict-mode
    // Playwright locators.
    const phoneQueries = [
      ...appTopBarSource.matchAll(/PHONE_QUERY\s*=\s*"([^"]+)"/g),
    ];
    expect(phoneQueries).toHaveLength(1);
    expect(phoneQueries[0][1]).toBe("(max-width: 760px)");

    // useSyncExternalStore is the single mechanism both bars use to read it.
    expect(appTopBarSource).toContain("useSyncExternalStore");
    expect(appTopBarSource).toContain("matchMedia");
  });

  it("renders MobileBottomTabs only on phone and AppTopBar tabs only off phone", () => {
    // The ternary swap in the top bar: phone -> title span, else -> tabs.
    expect(appTopBarSource).toMatch(
      /isPhone \? \(?\s*<span className="app-top-phone-title"/,
    );
    expect(appTopBarSource).toMatch(
      /<div\s*\n?\s*className="mode-switcher app-top-tabs"/,
    );
    // The bottom bar early-returns off phone.
    expect(appTopBarSource).toMatch(/if \(!isPhone\) return null;/);
  });

  it("matches appShell.css's phone clearance to the same breakpoint", () => {
    expect(appShellCss).toContain("@media (max-width: 760px)");
    // .app-body carries the bottom-tab clearance (zero composer clipping).
    expect(appShellCss).toMatch(
      /@media \(max-width: 760px\) \{\s*\.app-body \{\s*padding-bottom: calc\(52px \+ env\(safe-area-inset-bottom, 0px\)\);/,
    );
  });
});

describe("bottom tab bar sizing (native feel)", () => {
  it("is 52px + safe-area inset and fixed to the viewport bottom", () => {
    expect(appShellCss).toMatch(
      /\.mobile-bottom-tabs \{[^}]*position: fixed;/s,
    );
    expect(appShellCss).toMatch(/\.mobile-bottom-tabs \{[^}]*bottom: 0;/s);
    expect(appShellCss).toMatch(
      /\.mobile-bottom-tabs \{[^}]*height: calc\(52px \+ env\(safe-area-inset-bottom, 0px\)\);/s,
    );
  });

  it("gives every tab a >= 44px touch target", () => {
    expect(appShellCss).toMatch(
      /\.app-mtab \{[^}]*min-width: 44px;[^}]*min-height: 44px;/s,
    );
  });

  it("keeps the top bar a lean ~44px with safe-area top padding", () => {
    expect(appShellCss).toMatch(/\.app-top-bar \{[^}]*height: 44px;/s);
    expect(appShellCss).toMatch(
      /\.app-top-bar \{[^}]*padding: env\(safe-area-inset-top, 0px\) 10px 0;/s,
    );
  });
});

describe("mode tabs semantics", () => {
  it("covers the four canonical modes in order", () => {
    expect(WORKBENCH_MODES.map((m) => m.id)).toEqual([
      "projects",
      "chat",
      "design",
      "tomte",
    ]);
    // The display label is the plural, matching "Projects".
    expect(WORKBENCH_MODES.find((m) => m.id === "tomte")?.label).toBe("Tomtes");
  });

  it("marks the active tab with aria-selected and aria-current=page", () => {
    expect(appTopBarSource).toContain("aria-selected={isActive}");
    expect(appTopBarSource).toContain(
      'aria-current={isActive ? "page" : undefined}',
    );
    // Both bars tag every tab with data-mode-tab for stable locators.
    expect(appTopBarSource.match(/data-mode-tab=\{m\.id\}/g)).toHaveLength(2);
  });
});

describe("component CSS hygiene (conformance law)", () => {
  it("uses zero hardcoded hex/rgb/hsl colors in appShell.css", () => {
    // Strip CSS comments first — prose may mention color names.
    const css = appShellCss.replace(/\/\*[\s\S]*?\*\//g, "");
    expect(css).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
    expect(css).not.toMatch(/\brgba?\(/);
    expect(css).not.toMatch(/\bhsla?\(/);
  });

  it("puts no [data-theme=...] rule blocks in component CSS", () => {
    const css = appShellCss.replace(/\/\*[\s\S]*?\*\//g, "");
    // Zero rule blocks keyed on data-theme (the theme engine restamps tokens
    // on :root instead). The dark-only brand glow keeps a :root attribute
    // guard for the explicit-toggle case, which conformance.js checks.
    expect(css).not.toMatch(/\[data-theme[^\]]*\]\s*\{/);
    // Dark-only effects go through the media query instead.
    expect(css).toContain("@media (prefers-color-scheme: dark)");
  });

  it("uses only var(--...) tokens and color-mix for color values", () => {
    const css = appShellCss.replace(/\/\*[\s\S]*?\*\//g, "");
    // Every color-bearing declaration resolves to tokens or color-mix.
    const colorDecls = css.match(
      /(?:color|background|border|box-shadow|text-shadow)[^:]*:\s*[^;]+;/g,
    );
    expect(colorDecls).not.toBeNull();
    for (const decl of colorDecls ?? []) {
      const allowed =
        /var\(--/.test(decl) ||
        /color-mix\(/.test(decl) ||
        /transparent/.test(decl) ||
        /currentColor/.test(decl) ||
        /:\s*(none|inherit)/.test(decl);
      expect(allowed, decl).toBe(true);
    }
  });

  it("keeps the top bar and tab bars emoji-free", () => {
    const emoji = appTopBarSource.match(
      /[\u{1F300}-\u{1FAFF}\u{2600}-\u{27BF}]/u,
    );
    expect(emoji).toBeNull();
  });
});
