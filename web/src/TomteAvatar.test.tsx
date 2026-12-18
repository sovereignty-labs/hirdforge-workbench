// Vitest tests for the Tomte animated 3D sprite lane (transparent
// `*-anim.webp` loops). The repo runs Vitest in the node environment (no
// jsdom installed), so markup assertions use react-dom/server's
// renderToStaticMarkup — which doubles as the SSR safety check for the
// matchMedia-guarded `usePrefersReducedMotion` hook.

import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import {
  Tomte,
  TOMTE_ANIMATED_SPRITES,
  TOMTE_SPRITES,
  TOMTE_SPEAKING_ANIMATED_SPRITE,
  TOMTE_SPEAKING_SPRITE,
  tomteSpriteAnimated,
  tomteSpriteSrc,
} from "./TomteAvatar";
import type { TomteMood } from "./tomte";

const MOODS: TomteMood[] = ["asleep", "working", "done", "needs", "unwell"];

describe("Tomte sprite maps", () => {
  it("keeps the static TOMTE_SPRITES map intact for every mood", () => {
    for (const mood of MOODS) {
      expect(TOMTE_SPRITES[mood]).toBeTruthy();
      expect(TOMTE_SPRITES[mood]).not.toContain("-anim");
    }
  });

  it("exports an animated *-anim.webp loop per mood", () => {
    for (const mood of MOODS) {
      expect(TOMTE_ANIMATED_SPRITES[mood]).toBeTruthy();
      expect(TOMTE_ANIMATED_SPRITES[mood]).toContain("-anim");
    }
  });

  it("exports both speaking headset sprites", () => {
    expect(TOMTE_SPEAKING_SPRITE).toContain("speaking");
    expect(TOMTE_SPEAKING_SPRITE).not.toContain("-anim");
    expect(TOMTE_SPEAKING_ANIMATED_SPRITE).toContain("speaking-anim");
  });
});

describe("tomteSpriteAnimated / tomteSpriteSrc", () => {
  it("activates animation at size >= 40 without reduced motion", () => {
    expect(tomteSpriteAnimated(40, false)).toBe(true);
    expect(tomteSpriteAnimated(46, false)).toBe(true);
    expect(tomteSpriteAnimated(112, false)).toBe(true);
  });

  it("stays static below 40 or with reduced motion", () => {
    expect(tomteSpriteAnimated(28, false)).toBe(false);
    expect(tomteSpriteAnimated(39, false)).toBe(false);
    expect(tomteSpriteAnimated(112, true)).toBe(false);
  });

  it("picks the animated mood sprite at size >= 40", () => {
    for (const mood of MOODS) {
      expect(tomteSpriteSrc(mood, 64, false, false)).toBe(TOMTE_ANIMATED_SPRITES[mood]);
    }
  });

  it("picks the static mood sprite below 40", () => {
    for (const mood of MOODS) {
      expect(tomteSpriteSrc(mood, 28, false, false)).toBe(TOMTE_SPRITES[mood]);
    }
  });

  it("swaps to the speaking headset sprite when speaking", () => {
    expect(tomteSpriteSrc("done", 64, true, false)).toBe(TOMTE_SPEAKING_ANIMATED_SPRITE);
    expect(tomteSpriteSrc("done", 28, true, false)).toBe(TOMTE_SPEAKING_SPRITE);
  });

  it("falls back to the static speaking sprite under reduced motion", () => {
    expect(tomteSpriteSrc("working", 112, true, true)).toBe(TOMTE_SPEAKING_SPRITE);
    expect(tomteSpriteSrc("working", 112, false, true)).toBe(TOMTE_SPRITES.working);
  });
});

describe("<Tomte> sprite markup", () => {
  it("renders the animated sprite with data-tomte-animated at size >= 40", () => {
    for (const size of [40, 64, 96, 112]) {
      const html = renderToStaticMarkup(<Tomte mood="working" size={size} />);
      expect(html).toContain('data-tomte-animated="true"');
      expect(html).toContain("tm-sprite-animated");
      expect(html).toContain(TOMTE_ANIMATED_SPRITES.working);
    }
  });

  it("renders the static sprite without data-tomte-animated below 40", () => {
    const html = renderToStaticMarkup(<Tomte mood="working" size={28} />);
    expect(html).not.toContain("data-tomte-animated");
    expect(html).not.toContain("tm-sprite-animated");
    expect(html).toContain(TOMTE_SPRITES.working);
    expect(html).not.toContain(TOMTE_ANIMATED_SPRITES.working);
  });

  it("puts on the animated headset sprite when speaking at size >= 40", () => {
    const html = renderToStaticMarkup(<Tomte mood="done" size={64} speaking />);
    expect(html).toContain(TOMTE_SPEAKING_ANIMATED_SPRITE);
    expect(html).toContain('data-tomte-animated="true"');
    expect(html).toContain("tm-sprite-speaking");
  });

  it("puts on the static headset sprite when speaking below 40", () => {
    const html = renderToStaticMarkup(<Tomte mood="done" size={28} speaking />);
    expect(html).toContain(TOMTE_SPEAKING_SPRITE);
    expect(html).not.toContain(TOMTE_SPEAKING_ANIMATED_SPRITE);
    expect(html).not.toContain("data-tomte-animated");
    expect(html).toContain("tm-sprite-speaking");
  });

  it("keeps halo, identity tint, aria-label and particles intact", () => {
    const html = renderToStaticMarkup(
      <Tomte mood="asleep" size={112} identityId="tomte-42" />,
    );
    expect(html).toContain("tm-sprite-halo");
    expect(html).toContain("data-tomte-identity");
    expect(html).toContain("--tm-id-h");
    expect(html).toContain('aria-label="Tomte, asleep"');
    expect(html).toContain('data-tomte="asleep"');
    expect(html).toContain("tm-particles-asleep");
  });

  it("renders SSR-clean (no window/matchMedia) on the animated lane", () => {
    // renderToStaticMarkup with no window/matchMedia anywhere: the hook must
    // not throw and defaults to reduced-motion=false, so roomy sprites paint
    // the animated loop straight away (client-side effects refine it later).
    const html = renderToStaticMarkup(<Tomte mood="needs" size={112} />);
    expect(html).toContain(TOMTE_ANIMATED_SPRITES.needs);
    expect(html).toContain('data-tomte-animated="true"');
  });
});

describe("<Tomte variant=\"svg\">", () => {
  it("still renders the legacy SVG lane unchanged", () => {
    const html = renderToStaticMarkup(<Tomte mood="unwell" size={120} variant="svg" chip="hi" />);
    expect(html).toContain('data-tomte="unwell"');
    expect(html).toContain('aria-label="Tomte, unwell"');
    expect(html).toContain("tm-body"); // SVG interior hook
    expect(html).not.toContain("tm-sprite-wrap");
    expect(html).not.toContain("data-tomte-animated");
  });
});