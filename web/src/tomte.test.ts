/// <reference types="vite/client" />
import { describe, expect, it } from "vitest";
import { tomteSvg, type TomteMood } from "./tomte";
import ANIM_CSS from "./tomteAnimation.css?raw";
import TOMTE_TS from "./tomte.ts?raw";
import TOMTE_TSX from "./TomteAvatar.tsx?raw";

const MOODS: TomteMood[] = ["asleep", "working", "done", "needs", "unwell"];

// --- Pure-Node SVG helpers (no DOM/jsdom dependency; matches the rest of
// web/src/*.test.ts, which run in the default node environment) ---

/** Count occurrences of every opening tag with the given class token, so
 * assertions like "2 Zzz letters" survive without a DOM parser. */
function countTagWithClass(svg: string, tag: string, cls: string): number {
  const re = new RegExp(`<${tag}\\b[^>]*class="[^"]*\\b${cls}\\b[^"]*"`, "g");
  return (svg.match(re) ?? []).length;
}

/** True when some tag of the given name carries the class token. */
function hasTagWithClass(svg: string, tag: string, cls: string): boolean {
  return countTagWithClass(svg, tag, cls) > 0;
}

/** True when NO element in the SVG carries the class token. */
function lacksClass(svg: string, cls: string): boolean {
  return !new RegExp(`class="[^"]*\\b${cls}\\b[^"]*"`).test(svg);
}

/** Crude well-formedness check: every opened element (non-self-closing)
 * must be closed exactly once, in nesting order. Void SVG elements are
 * skipped; this catches the truncation/imbalance cases a DOM would too. */
function assertBalanced(svg: string): void {
  const VOID = new Set(["br", "hr", "img", "input", "link", "meta"]);
  const stack: string[] = [];
  const re = /<(\/?)([a-zA-Z][a-zA-Z0-9-]*)([^>]*?)(\/?)>/g;
  for (const m of svg.matchAll(re)) {
    const [, closing, name, , selfClosing] = m;
    if (VOID.has(name.toLowerCase()) || selfClosing === "/") continue;
    if (closing === "/") {
      expect(stack.pop(), `unbalanced </${name}> in SVG`).toBe(name);
    } else {
      stack.push(name);
    }
  }
  expect(stack, "unclosed elements in SVG").toEqual([]);
}

describe("tomteSvg — all moods render", () => {
  for (const mood of MOODS) {
    it(`renders a well-formed SVG for ${mood}`, () => {
      const svg = tomteSvg(mood, "x1", "ok");
      expect(svg.startsWith("<svg ")).toBe(true);
      expect(svg.endsWith("</svg>")).toBe(true);
      assertBalanced(svg);
      expect(svg).toContain(`aria-label="Tomte, ${mood}"`);
      expect(hasTagWithClass(svg, "g", `tm-body b-${mood}`)).toBe(true);
      // Lantern glass keeps the legacy hook and the new flame/halo hooks.
      expect(hasTagWithClass(svg, "rect", `glass g-${mood}`)).toBe(true);
      expect(hasTagWithClass(svg, "circle", `tm-halo g-${mood}`)).toBe(true);
      expect(hasTagWithClass(svg, "ellipse", `tm-flame g-${mood}`)).toBe(true);
      // Ambient scene halo is always present.
      expect(
        hasTagWithClass(svg, "circle", "tm-halo tm-halo-ambient"),
      ).toBe(true);
    });
  }

  it("asleep draws drifting Zzz letters", () => {
    const svg = tomteSvg("asleep", "z", "done");
    expect(countTagWithClass(svg, "text", "tm-zz-letter")).toBe(2);
    expect(hasTagWithClass(svg, "g", "tm-zz")).toBe(true);
  });

  it("working draws staggered sparks", () => {
    const svg = tomteSvg("working", "w", "done");
    expect(countTagWithClass(svg, "circle", "tm-spark")).toBe(3);
    expect(hasTagWithClass(svg, "g", "tm-sparks")).toBe(true);
    // Attentive eyes carry the mood hook for the glance animation.
    expect(hasTagWithClass(svg, "g", `tm-eyes eyes-working`)).toBe(true);
  });

  it("done draws the evidence chip in a settle-animated group", () => {
    const svg = tomteSvg("done", "d", "tests pass");
    expect(hasTagWithClass(svg, "g", "tm-chip")).toBe(true);
    expect(svg).toContain(">tests pass</text>");
  });

  it("needs draws the letter in a nudge-animated group", () => {
    const svg = tomteSvg("needs", "n", "done");
    expect(hasTagWithClass(svg, "g", "tm-letter")).toBe(true);
    expect(hasTagWithClass(svg, "rect", "")).toBe(true);
    // No chip is shown while the tomte needs you.
    expect(lacksClass(svg, "tm-chip")).toBe(true);
  });

  it("unwell draws a sweat drop", () => {
    const svg = tomteSvg("unwell", "u", "done");
    expect(hasTagWithClass(svg, "path", "tm-sweat")).toBe(true);
  });
});

describe("tomteSvg — XML escaping", () => {
  it("escapes every dangerous character in the chip text", () => {
    const chip = `<script>alert("x&y")</'`;
    const svg = tomteSvg("done", "e", chip);
    // Raw markup can never appear: no angle brackets or quote characters
    // survive from the chip string.
    expect(svg).not.toContain("<script>");
    expect(svg).toContain("&#60;script&#62;");
    expect(svg).toContain("&#34;");
    expect(svg).toContain("&#38;");
    expect(svg).toContain("&#39;");
    // The escaped text still lives in the chip's text node.
    const chipText = svg.match(
      /<g class="tm-chip[^"]*"[^>]*>[\s\S]*?<text[^>]*>([^<]*)<\/text>/,
    );
    expect(chipText).not.toBeNull();
    expect(chipText?.[1]).toContain("script");
    expect(chipText?.[1]).toContain("&");
    // Still balanced after hostile input.
    assertBalanced(svg);
  });

  it("an injected tag in the chip stays inert text", () => {
    const svg = tomteSvg("done", "e2", "<img src=x onerror=alert(1)>");
    // The literal <img ...> tag never appears; only its numeric-escaped form.
    expect(svg).not.toContain("<img");
    expect(svg).toContain("&#60;img");
    assertBalanced(svg);
    expect(tomteSvg("done", "e3", "a > b")).toContain("&#62;");
  });
});

describe("tomteSvg — unique gradient IDs", () => {
  it("emits gradients keyed by the supplied id", () => {
    const a = tomteSvg("working", "aaa", "done");
    const b = tomteSvg("working", "bbb", "done");
    // Lantern gradient is g<id>, ambient scene gradient is a<id>.
    expect(a).toContain('id="gaaa"');
    expect(a).toContain('id="aaaa"');
    expect(b).toContain('id="gbbb"');
    expect(b).toContain('id="abbb"');
    expect(a).not.toContain('id="gbbb"');
    expect(a).not.toContain('id="abbb"');
    // References resolve to their own gradients, never the other instance's.
    expect(a).toContain("url(#gaaa)");
    expect(a).toContain("url(#aaaa)");
    expect(b).toContain("url(#gbbb)");
    expect(b).toContain("url(#abbb)");
    expect(b).not.toContain("url(#gaaa)");
  });

  it("every id reference in one SVG has a matching definition", () => {
    for (const mood of MOODS) {
      const svg = tomteSvg(mood, "ref", "done");
      const defined = new Set<string>(
        Array.from(svg.matchAll(/<(?:radial|linear)Gradient\b[^>]*id="([^"]+)"/g)).map(
          (m) => m[1],
        ),
      );
      const refs = svg.match(/url\(#([^)]+)\)/g) ?? [];
      expect(refs.length).toBeGreaterThan(0);
      for (const r of refs) {
        const id = r.slice(5, -1);
        expect(defined.has(id), `missing definition for url(#${id})`).toBe(
          true,
        );
      }
    }
  });
});

describe("tomte.ts — fixed palette rule", () => {
  it("body palette constants never reference the mood table", () => {
    // The P palette literal must not contain any mood-dependent lamp colour
    // or read from ST; only lantern/face pieces use the mood record.
    const paletteLine = TOMTE_TS.split("\n").find((l: string) =>
      l.startsWith("const P="),
    );
    expect(paletteLine).toBeDefined();
    expect(paletteLine).not.toContain("#31E0A3");
    expect(paletteLine).not.toContain("#FF8B5A");
    expect(paletteLine).not.toContain("#FF6B6B");
    expect(paletteLine).not.toContain("ST[");
    // Body pieces use P.* only; no mood-dependent fills on the body.
    expect(TOMTE_TS).toContain("const E=P.eye;");
  });

  it("escapeXml is still the only path for the chip into markup", () => {
    expect(TOMTE_TS).toContain("${escapeXml(chip)}");
    // The chip must never be interpolated raw anywhere.
    expect(TOMTE_TS).not.toMatch(/\$\{chip\}/);
  });
});

describe("animation hooks", () => {
  it("every tm-* class hook present in rendered markup is styled in tomteAnimation.css", () => {
    const classes = new Set<string>();
    for (const mood of MOODS) {
      // chip is intentionally hostile: escaping must not disturb class hooks.
      const svg = tomteSvg(mood, "cov", 'chip <b>"&"');
      for (const m of svg.matchAll(/class="([^"]*)"/g)) {
        for (const token of m[1].split(/\s+/)) {
          if (token.startsWith("tm-")) classes.add(token);
        }
      }
    }
    expect(classes.size).toBeGreaterThanOrEqual(8);
    for (const cls of classes) {
      expect(ANIM_CSS).toContain(`.${cls}`);
    }
  });

  it("emits tm-* hooks for ambient halo, body, eyes, flames, sparks, sweat, zzz, chip, letter", () => {
    for (const mood of MOODS) {
      const svg = tomteSvg(mood, "hook", "ok");
      expect(svg).toContain("tm-halo tm-halo-ambient");
      expect(svg).toContain(`tm-body b-${mood}`);
      expect(svg).toContain(`tm-eyes eyes-${mood}`);
      expect(svg).toContain(`tm-flame g-${mood}`);
    }
    expect(tomteSvg("working", "h", "ok")).toContain("tm-spark");
    expect(tomteSvg("asleep", "h", "ok")).toContain("tm-zz-letter");
    expect(tomteSvg("unwell", "h", "ok")).toContain("tm-sweat");
    expect(tomteSvg("done", "h", "ok")).toContain("tm-chip");
    expect(tomteSvg("needs", "h", "ok")).toContain("tm-letter");
  });

  it("mood-specific animation hooks exist for the moods that animate", () => {
    // Every mood body is a transform anchor; lantern halos animate for the
    // four active moods (asleep rests quietly).
    for (const mood of MOODS) {
      expect(ANIM_CSS).toContain(`.tm-body.b-${mood}`);
    }
    for (const mood of ["working", "done", "needs", "unwell"] as const) {
      expect(ANIM_CSS).toContain(`.tm-halo.g-${mood}`);
    }
    expect(ANIM_CSS).toContain(".tm-flame.g-working");
    expect(ANIM_CSS).toContain(".tm-flame.g-unwell");
    expect(ANIM_CSS).toContain(".tm-eyes.eyes-working");
    expect(ANIM_CSS).toContain(".tm-zz .tm-zz-letter");
    expect(ANIM_CSS).toContain(".tm-sparks .tm-spark");
    expect(ANIM_CSS).toContain(".tm-sweat");
    expect(ANIM_CSS).toContain(".tm-letter");
    expect(ANIM_CSS).toContain(".tm-chip");
  });

  it("animates SVG pieces with explicit transform anchors", () => {
    // No drift without anchors: every animated group gets fill-box + origin.
    const anchors = ANIM_CSS.match(/transform-box:\s*fill-box;/g) ?? [];
    const origins = ANIM_CSS.match(/transform-origin:/g) ?? [];
    expect(anchors.length).toBeGreaterThanOrEqual(8);
    expect(origins.length).toBeGreaterThanOrEqual(8);
  });

  it("keyframes are prefixed tm- so they cannot collide with theme.css", () => {
    const frames = ANIM_CSS.match(/@keyframes\s+[A-Za-z0-9_-]+/g) ?? [];
    expect(frames.length).toBeGreaterThan(5);
    for (const f of frames) {
      expect(f).toMatch(/@keyframes tm-/);
    }
  });

  it("animation sheet uses no hardcoded hex colors", () => {
    // Visuals ride the existing SVG fills via opacity/filters only.
    expect(ANIM_CSS).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
  });

  it("respects prefers-reduced-motion by disabling all tomte animation", () => {
    expect(ANIM_CSS).toContain("@media (prefers-reduced-motion: reduce)");
    const reduceBlock = ANIM_CSS.slice(
      ANIM_CSS.indexOf("@media (prefers-reduced-motion: reduce)"),
    );
    expect(reduceBlock).toContain("animation: none !important;");
    expect(reduceBlock).toContain("transition: none !important;");
  });
});

describe("TomteAvatar.tsx wiring", () => {
  it("imports the dedicated animation sheet", () => {
    expect(TOMTE_TSX).toContain('import "./tomteAnimation.css";');
  });
});