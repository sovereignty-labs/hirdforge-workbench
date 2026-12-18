import { describe, expect, it } from "vitest";
import themeCss from "./theme.css?raw";
import { contrastRatio } from "./themes/themePacks.test";

const WCAG_AA_NORMAL = 4.5;

function extractTokens(block: string): Record<string, string> {
  const out: Record<string, string> = {};
  const re = /--([a-z0-9-]+)\s*:\s*(#[0-9a-fA-F]{3,6})\s*;/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(block)) !== null) {
    out[m[1]!] = m[2]!;
  }
  return out;
}

function findBlock(css: string, selectorRegex: RegExp): string {
  const m = css.match(selectorRegex);
  if (!m) {
    throw new Error(`Could not find CSS block matching ${selectorRegex}`);
  }
  return m[1]!;
}

describe("theme.css WCAG AA (>= 4.5:1) contrast audit for Dark and Light skins", () => {
  const skins = [
    {
      name: "Light (:root default)",
      tokens: extractTokens(
        findBlock(themeCss, /:root\s*\{\s*color-scheme:\s*light;([\s\S]*?)\}/),
      ),
    },
    {
      name: "Light (:root[data-theme='light'])",
      tokens: extractTokens(
        findBlock(
          themeCss,
          /:root\[data-theme="light"\]\s*\{([\s\S]*?)\}/,
        ),
      ),
    },
    {
      name: "Dark (@media prefers-color-scheme: dark)",
      tokens: extractTokens(
        findBlock(
          themeCss,
          /@media\s*\(prefers-color-scheme:\s*dark\)\s*\{\s*:root\s*\{([\s\S]*?)\}\s*\}/,
        ),
      ),
    },
    {
      name: "Dark (:root[data-theme='dark'])",
      tokens: extractTokens(
        findBlock(
          themeCss,
          /:root\[data-theme="dark"\]\s*\{([\s\S]*?)\}/,
        ),
      ),
    },
  ];

  for (const skin of skins) {
    describe(skin.name, () => {
      const surfaces = ["ground", "surface", "surface-2"] as const;
      const textTokens = ["text", "text-2", "text-3"] as const;

      for (const fg of textTokens) {
        for (const bg of surfaces) {
          it(`--${fg} on --${bg} >= ${WCAG_AA_NORMAL}:1`, () => {
            expect(skin.tokens[fg]).toBeDefined();
            expect(skin.tokens[bg]).toBeDefined();
            const ratio = contrastRatio(skin.tokens[fg]!, skin.tokens[bg]!);
            expect(
              ratio,
              `${skin.name}: --${fg} (${skin.tokens[fg]}) on --${bg} (${skin.tokens[bg]}) = ${ratio.toFixed(2)}:1`,
            ).toBeGreaterThanOrEqual(WCAG_AA_NORMAL);
          });
        }
      }

      it(`--accent-ink on --accent >= ${WCAG_AA_NORMAL}:1`, () => {
        const ratio = contrastRatio(
          skin.tokens["accent-ink"]!,
          skin.tokens["accent"]!,
        );
        expect(ratio).toBeGreaterThanOrEqual(WCAG_AA_NORMAL);
      });
    });
  }

  it("does not dim .turn-meta secondary metadata below full opacity", () => {
    const turnMetaBlock = findBlock(themeCss, /\.turn-meta\s*\{([\s\S]*?)\}/);
    expect(turnMetaBlock).not.toMatch(/opacity:\s*0\.[0-8]/);
  });

  it("removes cryptic arrow pseudo-element from .thread-facts", () => {
    expect(themeCss).not.toContain('.thread-facts .word-menu::before');
  });
});
