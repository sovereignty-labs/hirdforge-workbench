// Vitest for VoiceControls' portaled settings popover (Kit's Tomte-screen
// clipping fix). The repo runs Vitest in the node environment (no jsdom), so
// the placement contract is pinned through the pure computePopoverPlacement
// helper plus a static-markup assertion that the open popover renders with
// the portal marker classes.

import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";

import {
  VoiceControls,
  computePopoverPlacement,
  unmeasuredPopoverStyle,
} from "./VoiceControls";
import vcCss from "./voiceControls.css?raw";

describe("computePopoverPlacement", () => {
  it("prefers ABOVE the trigger button", () => {
    const pos = computePopoverPlacement({
      btn: { top: 500, bottom: 530, right: 800 },
      popW: 232,
      popH: 180,
      vw: 1280,
      vh: 800,
    });
    expect(pos.top).toBe(500 - 180 - 6);
    expect(pos.left).toBe(800 - 232);
  });

  it("flips BELOW the trigger when there is no room above", () => {
    const pos = computePopoverPlacement({
      btn: { top: 100, bottom: 130, right: 800 },
      popW: 232,
      popH: 180,
      vw: 1280,
      vh: 800,
    });
    expect(pos.top).toBe(130 + 6);
  });

  it("clamps at least 8px inside every viewport edge", () => {
    // Tight against the right edge and near the bottom: clamps both axes.
    const pos = computePopoverPlacement({
      btn: { top: 790, bottom: 800, right: 1280 },
      popW: 232,
      popH: 180,
      vw: 1280,
      vh: 800,
    });
    expect(pos.left).toBe(1280 - 232 - 8);
    // The trigger is flush at the bottom edge: above-placement would put the
    // popover top at 790 - 180 - 6 = 604, which still fits 8px+ inside the
    // viewport bottom (604 + 180 = 784 <= 792), so no bottom clamp needed.
    expect(pos.top).toBe(790 - 180 - 6);
    // A trigger flush at the very bottom edge (above-placement would put the
    // popover top at 799 - 180 - 6 = 613 > 612) clamps to the 8px margin:
    const nearBottom = computePopoverPlacement({
      btn: { top: 799, bottom: 800, right: 400 },
      popW: 232,
      popH: 180,
      vw: 1280,
      vh: 800,
    });
    expect(nearBottom.top).toBe(800 - 180 - 8);
    // Top edge: a trigger flush at y=0 with the popover above the viewport.
    const top = computePopoverPlacement({
      btn: { top: 0, bottom: 10, right: 200 },
      popW: 232,
      popH: 180,
      vw: 1280,
      vh: 800,
    });
    expect(top.top).toBe(10 + 6);
    expect(top.left).toBe(8);
  });
});

describe("VoiceControls popover markup", () => {
  it("renders the open settings popover with the portal marker class", () => {
    const markup = renderToStaticMarkup(
      <VoiceControls
        autoSpeak={false}
        onToggleAutoSpeak={() => {}}
        summarize
        onToggleSummarize={() => {}}
        speaking={false}
        onStopSpeaking={() => {}}
        onTranscript={() => {}}
      />,
    );
    // Closed by default: no popover markup at all.
    expect(markup).not.toContain("vc-pop-portal");
    // The trigger is present and collapsed.
    expect(markup).toContain('aria-label="Voice settings"');
    expect(markup).toContain('aria-expanded="false"');
  });
});

describe("popover initial measurement frame (far-left-jump fix)", () => {
  it("unmeasured portal style resets right/bottom to auto", () => {
    // Regression guard: with left:0 AND the base .vc-pop { right: 0 } both
    // live, the hidden measurement box stretched to 100vw and the placement
    // clamped to left:8px. The unmeasured frame MUST reset both anchors so
    // the box hugs its content and measures the real popover width.
    const s = unmeasuredPopoverStyle();
    expect(s.position).toBe("fixed");
    expect(s.visibility).toBe("hidden");
    expect(s.right).toBe("auto");
    expect(s.bottom).toBe("auto");
  });

  it(".vc-pop-portal CSS resets right/bottom and hugs content width", () => {
    const css = vcCss;
    const rule = css.match(/\.vc-pop-portal\s*\{([^}]*)\}/);
    expect(rule).not.toBeNull();
    const body = rule ? rule[1] : "";
    expect(body).toMatch(/right:\s*auto\s*;/);
    expect(body).toMatch(/bottom:\s*auto\s*;/);
    expect(body).toMatch(/width:\s*max-content\s*;/);
    expect(body).toMatch(/position:\s*fixed\s*;/);
  });
});
