import { describe, expect, it } from "vitest";
import { BUILTIN_THEME_PACKS } from "./presets";
import type { ThemeTokenMap } from "./types";

/* --------------------------------------------------------------------------
 * WCAG 2.1 relative-luminance / contrast helpers (pure Node, no DOM).
 * ------------------------------------------------------------------------ */

function channelLuminance(c: number): number {
  return c <= 0.03928 ? c / 12.92 : Math.pow((c + 0.055) / 1.055, 2.4);
}

export function relativeLuminance(hex: string): number {
  const clean = hex.trim().replace(/^#/, "");
  const full =
    clean.length === 3
      ? clean
          .split("")
          .map((ch) => ch + ch)
          .join("")
      : clean;
  const r = parseInt(full.slice(0, 2), 16) / 255;
  const g = parseInt(full.slice(2, 4), 16) / 255;
  const b = parseInt(full.slice(4, 6), 16) / 255;
  return (
    0.2126 * channelLuminance(r) +
    0.7152 * channelLuminance(g) +
    0.0722 * channelLuminance(b)
  );
}

export function contrastRatio(a: string, b: string): number {
  const l1 = relativeLuminance(a);
  const l2 = relativeLuminance(b);
  const [hi, lo] = l1 > l2 ? [l1, l2] : [l2, l1];
  return (hi + 0.05) / (lo + 0.05);
}

/* The retired palette (the design system's FORBIDDEN set — mirrored from
 * frontend-tests/conformance.js; keep the two in sync). */
const FORBIDDEN = [
  "#B25E36", "#D08453",
  "#F1F1F4", "#141319", "#FBFBFC", "#1B1A21",
  "#EAEAEF", "#232128", "#DEDCE4", "#332F3B",
  "#211F28", "#ECE8E3", "#57525F", "#A8A2B0",
  "#8B8694", "#736E7C", "#3E9E6D", "#63BC8C",
  "#B98A22", "#E0B455", "#CC4E3B", "#E2664F",
];

/* Light-theme glare ceiling: near-white ground/surface is blinding in daylight
 * mode. Both must sit at or below this relative luminance. */
const LIGHT_GLARE_CEILING = 0.86;

const WCAG_AA = 4.5;

function tokenMaps(pack: (typeof BUILTIN_THEME_PACKS)[number]): ThemeTokenMap[] {
  if (pack.mode === "adaptive") {
    const maps: ThemeTokenMap[] = [];
    if (pack.darkTokens) maps.push(pack.darkTokens);
    if (pack.lightTokens) maps.push(pack.lightTokens);
    return maps;
  }
  return pack.tokens ? [pack.tokens] : [];
}

function isDarkTokens(tokens: ThemeTokenMap): boolean {
  return relativeLuminance(tokens.ground) < 0.5;
}

describe("built-in theme packs: WCAG AA contrast", () => {
  it("ships the expected built-in pack roster (13 packs)", () => {
    expect(BUILTIN_THEME_PACKS).toHaveLength(13);
    const ids = BUILTIN_THEME_PACKS.map((p) => p.id);
    expect(new Set(ids).size).toBe(ids.length);
    for (const id of [
      "phosphor",
      "forge-amber",
      "nordic-slate",
      "cobalt-studio",
      "botanical-paper",
      "high-contrast",
      "nordic-mist",
      "warm-stone",
      "valhalla-pine",
      "twilight-dusk",
      "copper-hearth",
      "astras-alloy",
      "neons-arc",
    ]) {
      expect(ids).toContain(id);
    }
  });

  it("ships Astra's Alloy with dark and light instrument palettes", () => {
    const pack = BUILTIN_THEME_PACKS.find((p) => p.id === "astras-alloy")!;
    expect(pack).toMatchObject({
      name: "Astra's Alloy",
      author: "Astra",
      mode: "adaptive",
      builtIn: true,
    });
    expect(isDarkTokens(pack.darkTokens!)).toBe(true);
    expect(isDarkTokens(pack.lightTokens!)).toBe(false);
    for (const t of tokenMaps(pack)) {
      for (const bg of ["ground", "surface", "surface-2"] as const) {
        for (const fg of ["text", "text-2", "text-3", "accent", "accent-2", "good", "warn", "crit"] as const) {
          expect(contrastRatio(t[fg], t[bg]), `${fg} on ${bg}`).toBeGreaterThanOrEqual(WCAG_AA);
        }
      }
      expect(contrastRatio(t["accent-ink"], t["accent-2"])).toBeGreaterThanOrEqual(WCAG_AA);
    }
  });

  it("ships Neon's Arc with adaptive dark/light palettes and sharp radius scale", () => {
    const pack = BUILTIN_THEME_PACKS.find((p) => p.id === "neons-arc")!;
    expect(pack).toMatchObject({
      name: "Neon's Arc",
      author: "Neon",
      mode: "adaptive",
      builtIn: true,
      radiusScale: "sharp",
    });
    expect(isDarkTokens(pack.darkTokens!)).toBe(true);
    expect(isDarkTokens(pack.lightTokens!)).toBe(false);
    for (const t of tokenMaps(pack)) {
      for (const bg of ["ground", "surface", "surface-2"] as const) {
        for (const fg of ["text", "text-2", "text-3"] as const) {
          expect(contrastRatio(t[fg], t[bg]), `${fg} on ${bg}`).toBeGreaterThanOrEqual(WCAG_AA);
        }
      }
      for (const fg of ["accent", "accent-2", "good", "warn", "crit"] as const) {
        expect(contrastRatio(t[fg], t.surface), `${fg} on surface`).toBeGreaterThanOrEqual(WCAG_AA);
      }
      expect(contrastRatio(t["accent-ink"], t.accent)).toBeGreaterThanOrEqual(WCAG_AA);
      expect(contrastRatio(t["accent-ink"], t["accent-2"])).toBeGreaterThanOrEqual(WCAG_AA);
    }
    expect(relativeLuminance(pack.lightTokens!.ground)).toBeLessThanOrEqual(LIGHT_GLARE_CEILING);
    expect(relativeLuminance(pack.lightTokens!.surface)).toBeLessThanOrEqual(LIGHT_GLARE_CEILING);
    expect(relativeLuminance(pack.lightTokens!["surface-2"])).toBeLessThan(
      relativeLuminance(pack.lightTokens!.ground),
    );
    expect(relativeLuminance(pack.lightTokens!.ground)).toBeLessThan(
      relativeLuminance(pack.lightTokens!.surface),
    );
  });

  for (const pack of BUILTIN_THEME_PACKS) {
    describe(`theme pack "${pack.id}"`, () => {
      it("has token maps for every variant", () => {
        expect(tokenMaps(pack).length).toBeGreaterThanOrEqual(1);
      });

      for (const tokens of tokenMaps(pack)) {
        const label =
          pack.mode === "adaptive"
            ? isDarkTokens(tokens)
              ? "dark variant"
              : "light variant"
            : "tokens";

        it(`${label}: text on ground and surface >= ${WCAG_AA}:1`, () => {
          expect(contrastRatio(tokens.text, tokens.ground)).toBeGreaterThanOrEqual(WCAG_AA);
          expect(contrastRatio(tokens.text, tokens.surface)).toBeGreaterThanOrEqual(WCAG_AA);
        });

        it(`${label}: text-2 on ground and surface >= ${WCAG_AA}:1`, () => {
          expect(contrastRatio(tokens["text-2"], tokens.ground)).toBeGreaterThanOrEqual(WCAG_AA);
          expect(contrastRatio(tokens["text-2"], tokens.surface)).toBeGreaterThanOrEqual(WCAG_AA);
        });

        it(`${label}: text-3 on ground and surface >= ${WCAG_AA}:1`, () => {
          expect(contrastRatio(tokens["text-3"], tokens.ground)).toBeGreaterThanOrEqual(WCAG_AA);
          expect(contrastRatio(tokens["text-3"], tokens.surface)).toBeGreaterThanOrEqual(WCAG_AA);
        });

        it(`${label}: accent-ink on accent >= ${WCAG_AA}:1`, () => {
          expect(contrastRatio(tokens["accent-ink"], tokens.accent)).toBeGreaterThanOrEqual(
            WCAG_AA,
          );
        });
      }
    });
  }
});

describe("built-in theme packs: light-mode glare ceiling", () => {
  it("no light ground or surface is a blinding near-white (luminance <= 0.86)", () => {
    for (const pack of BUILTIN_THEME_PACKS) {
      if (pack.mode === "light") {
        expect(
          relativeLuminance(pack.tokens!.ground),
          `${pack.id} ground too bright`,
        ).toBeLessThanOrEqual(LIGHT_GLARE_CEILING);
        expect(
          relativeLuminance(pack.tokens!.surface),
          `${pack.id} surface too bright`,
        ).toBeLessThanOrEqual(LIGHT_GLARE_CEILING);
      }
      if (pack.mode === "adaptive") {
        const lt = pack.lightTokens!;
        expect(relativeLuminance(lt.ground), `${pack.id} light ground too bright`).toBeLessThanOrEqual(
          LIGHT_GLARE_CEILING,
        );
        expect(relativeLuminance(lt.surface), `${pack.id} light surface too bright`).toBeLessThanOrEqual(
          LIGHT_GLARE_CEILING,
        );
      }
    }
  });

  it("light variants are clearly layered: surface lifts above ground; surface-2 insets deeper", () => {
    const lightMaps = BUILTIN_THEME_PACKS.flatMap((p) =>
      p.mode === "adaptive" ? [p.lightTokens!] : p.mode === "light" ? [p.tokens!] : [],
    );
    for (const t of lightMaps) {
      // ground lifts to a lighter surface; surface-2 insets deeper than ground
      expect(relativeLuminance(t.ground)).toBeLessThan(relativeLuminance(t.surface));
      expect(relativeLuminance(t["surface-2"])).toBeLessThan(relativeLuminance(t.ground));
    }
  });
});

describe("built-in theme packs: forbidden palette and colour law", () => {
  it("contains no retired FORBIDDEN hex in any token", () => {
    for (const pack of BUILTIN_THEME_PACKS) {
      for (const tokens of tokenMaps(pack)) {
        for (const [key, value] of Object.entries(tokens)) {
          const upper = value.toUpperCase();
          for (const forbidden of FORBIDDEN) {
            expect(
              upper,
              `${pack.id}.${key} uses retired hex ${forbidden}`,
            ).not.toBe(forbidden);
          }
        }
      }
    }
  });

  it("honours the operator/machine colour law: good cool/green, warn warm, crit red", () => {
    const rgb = (hex: string): [number, number, number] => {
      const clean = hex.replace(/^#/, "");
      return [
        parseInt(clean.slice(0, 2), 16),
        parseInt(clean.slice(2, 4), 16),
        parseInt(clean.slice(4, 6), 16),
      ];
    };
    for (const pack of BUILTIN_THEME_PACKS) {
      for (const tokens of tokenMaps(pack)) {
        const [gr, gg, gb] = rgb(tokens.good);
        expect(gg, `${pack.id} good should be green-dominant`).toBeGreaterThanOrEqual(gr);
        expect(gg).toBeGreaterThanOrEqual(gb);
        const [wr, wg, wb] = rgb(tokens.warn);
        expect(wr, `${pack.id} warn should be warm (red-dominant)`).toBeGreaterThan(wg);
        expect(wg).toBeGreaterThan(wb);
        const [cr2, cg, cb] = rgb(tokens.crit);
        expect(cr2, `${pack.id} crit should be red-dominant`).toBeGreaterThan(cg);
        expect(cr2).toBeGreaterThan(cb);
      }
    }
  });
});
