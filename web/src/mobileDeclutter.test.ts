// Pre-alpha mobile UX declutter (feat/mobile-thread-declutter).
// Source-level + lifecycle unit contracts pinning the phone (<= 760px)
// declutter and desktop invariance:
//   1. single-row .thread-head (title min-width 72px, consolidated alerts,
//      visible More ellipsis icon, reachable Thread Info, hidden Tile/quota)
//   2. inline .vc inside the composer bar (VoiceControls rendered on phones,
//      inline selectors toggle, mobile rules strictly scoped to <= 760px)
//   3. keyboard-open helper + pinch-zoom / editable-focus lifecycle
//   4. >= 40px coarse-pointer touch targets + zero hardcoded hex/rgb
// Pure-Node Vitest (?raw imports + mock DOM targets) — no jsdom needed.

import { describe, expect, it } from "vitest";
import {
  attachPhoneKeyboardOpen,
  isEditableFocusElement,
  isPhoneKeyboardOpen,
  KBD_OPEN_SHRINK_PX,
  type FocusElementLike,
  type KeyboardDocumentLike,
  type KeyboardWindowLike,
} from "./AppTopBar";
import appSource from "./App.tsx?raw";
import appShellCss from "./appShell.css?raw";
import composerSource from "./Composer.tsx?raw";
import composerShellSource from "./ComposerShell.tsx?raw";
import composerShellCss from "./composerShell.css?raw";
import themeCss from "./theme.css?raw";
import voiceControlsCss from "./voiceControls.css?raw";

/** Isolated @media (max-width: 760px) block containing `needle` (brace-matched). */
function phoneMediaBlock(css: string, needle: string): string {
  const marker = "@media (max-width: 760px)";
  let idx = css.indexOf(marker);
  while (idx !== -1) {
    const start = css.indexOf("{", idx);
    if (start === -1) break;
    let depth = 0;
    let end = start;
    for (let i = start; i < css.length; i += 1) {
      if (css[i] === "{") depth += 1;
      else if (css[i] === "}") {
        depth -= 1;
        if (depth === 0) {
          end = i;
          break;
        }
      }
    }
    const block = css.slice(start, end + 1);
    if (block.includes(needle)) return block;
    idx = css.indexOf(marker, idx + 1);
  }
  throw new Error(`no @media (max-width: 760px) block containing ${needle}`);
}

/** Isolated @media block for an arbitrary query marker containing `needle`. */
function mediaBlock(css: string, marker: string, needle?: string): string {
  let idx = css.indexOf(marker);
  while (idx !== -1) {
    const start = css.indexOf("{", idx);
    if (start === -1) break;
    let depth = 0;
    let end = start;
    for (let i = start; i < css.length; i += 1) {
      if (css[i] === "{") depth += 1;
      else if (css[i] === "}") {
        depth -= 1;
        if (depth === 0) {
          end = i;
          break;
        }
      }
    }
    const block = css.slice(start, end + 1);
    if (needle === undefined || block.includes(needle)) return block;
    idx = css.indexOf(marker, idx + 1);
  }
  throw new Error(`missing ${marker}${needle ? ` containing ${needle}` : ""}`);
}

describe("Change 1: lean single-row .thread-head on phones", () => {
  const block = phoneMediaBlock(themeCss, ".thread-head {");
  const headRule = block.match(/\.thread-head \{([^}]*)\}/);

  it("thread-head never wraps onto a second row", () => {
    expect(headRule).not.toBeNull();
    expect(headRule![1]).toMatch(/flex-wrap:\s*nowrap\s*;/);
  });

  it("thread-head drops the duplicate env(safe-area-inset-top) padding", () => {
    expect(headRule![1]).not.toMatch(/env\(safe-area-inset-top/);
    expect(headRule![1]).toMatch(/padding:\s*3px 8px\s*;/);
    expect(headRule![1]).toMatch(/min-height:\s*40px\s*;/);
  });

  it("thread-heading reserves >= 72px so attention pills cannot crush the title", () => {
    const heading = block.match(/\.thread-heading \{([^}]*)\}/);
    expect(heading).not.toBeNull();
    expect(heading![1]).toMatch(/min-width:\s*72px\s*;/);
    expect(heading![1]).toMatch(/flex:\s*1 1 0\s*;/);
  });

  it("head actions stay on the single row (no full-width wrap)", () => {
    const actions = block.match(/\.head-actions \{([^}]*)\}/);
    expect(actions).not.toBeNull();
    expect(actions![1]).toMatch(/flex:\s*0 0 auto\s*;/);
    expect(actions![1]).toMatch(/overflow:\s*visible\s*;/);
    expect(block).not.toMatch(/\.head-actions \{[^}]*flex:\s*1 0 100%/);
  });

  it("hides desktop-only quota pill, Tile button, and header info wrap on phones without wrapping AntigravityQuota", () => {
    expect(block).toMatch(/\.head-actions \.agy-quota-root/);
    expect(block).toMatch(/\.head-actions \.head-info-wrap/);
    expect(block).toMatch(/\.head-actions \[data-autotile-toggle\]/);
    expect(appSource).not.toContain('className="head-agy"');
    expect(appSource).not.toContain("data-head-agy");
  });

  it("consolidates multiple attention pills on phones into one bounded badge", () => {
    expect(appSource).toContain("data-head-alerts");
    expect(appSource).toContain("data-head-alerts-pop");
    expect(block).toMatch(/\.head-actions \.pill,\s*\.head-actions \.head-status \{[^}]*max-width:\s*112px/s);
  });

  it("hides the PRs toggle only when no PRs are linked (data-pr-count=0)", () => {
    expect(block).toMatch(
      /\.head-actions \[data-pr-link-toggle\]\[data-pr-count="0"\]/,
    );
    expect(appSource).toContain("data-pr-count={threadPulls.length}");
  });

  it("keeps Link/Watch PRs and Thread info reachable in More strictly on phones", () => {
    expect(appSource).toContain("data-more-pr-link-toggle");
    const menuIdx = appSource.indexOf("data-more-pr-link-toggle");
    const guardIdx = appSource.lastIndexOf(
      "{isPhone && threadPulls.length === 0 && (",
      menuIdx,
    );
    expect(guardIdx).toBeGreaterThanOrEqual(0);
    expect(appSource).toContain("data-more-thread-info-toggle");
    expect(appSource).toContain("<EllipsisIcon />");
    expect(appSource).toContain('aria-label={isPhone ? "More" : undefined}');
  });

  it("Git label rides a .btn-label span so E2E data-git-toggle stays 1-tap", () => {
    expect(appSource).toContain('className="btn-label">Git</span>');
    expect(block).toMatch(/\[data-git-toggle\] \.btn-label/);
    expect(block).toMatch(/min-width:\s*36px/);
  });

  it("coarse-pointer rules restore >= 40px touch targets with matching specificity", () => {
    const coarse = mediaBlock(themeCss, "@media (pointer: coarse)", ".composer-shell-bar");
    expect(coarse).toContain(".thread-head > .icon-btn.mobile-only");
    expect(coarse).toContain(".composer-shell-bar > .icon-btn");
    expect(coarse).toContain(".composer-shell-bar > .composer-shell-selectors-toggle");
    expect(coarse).toContain(".composer-shell-bar .send-btn");
    expect(coarse).toContain(".head-actions [data-git-toggle]");
    expect(coarse).toContain(".head-actions [data-more-toggle]");
    expect(coarse).toMatch(/min-width:\s*40px/);
    expect(coarse).toMatch(/min-height:\s*40px/);
    // Coarse overrides must follow the <= 760px phone block.
    expect(themeCss.lastIndexOf("@media (pointer: coarse)")).toBeGreaterThan(
      themeCss.indexOf("@media (max-width: 760px)"),
    );
  });
});

describe("Change 2: compact composer + inline VoiceControls on phones, desktop invariant", () => {
  it("Composer renders VoiceControls on phones too (no && !isPhone suppression) and preserves desktop 160px maxHeight floor", () => {
    expect(composerSource).not.toContain("onToggleVoiceAutoSpeak && !isPhone");
    expect(composerSource).toContain("onToggleVoiceAutoSpeak ? (");
    expect(composerSource).toContain("isPhone ? phoneFloor : 160");
  });

  it("composerShell bar stays strictly single-row nowrap for inline .vc", () => {
    const block = phoneMediaBlock(composerShellCss, ".composer-shell-bar {");
    const bar = block.match(/\.composer-shell-bar \{([^}]*)\}/);
    expect(bar).not.toBeNull();
    expect(bar![1]).toMatch(/flex-wrap:\s*nowrap\s*;/);
    expect(bar![1]).toMatch(/padding:\s*4px 2px 6px\s*;/);
    const vc = block.match(/\.composer-shell-bar > \.vc \{([^}]*)\}/);
    expect(vc).not.toBeNull();
    expect(vc![1]).toMatch(/flex:\s*0 1 auto\s*;/);
    expect(vc![1]).not.toMatch(/flex:\s*1 0 100%/);
  });

  it("ComposerShell places the mobile selectors toggle inline inside .composer-shell-bar", () => {
    expect(composerShellSource).toContain("data-composer-selectors-toggle");
    const barIdx = composerShellSource.indexOf('<div className="composer-shell-bar">');
    const toggleIdx = composerShellSource.indexOf("data-composer-selectors-toggle");
    expect(barIdx).toBeGreaterThan(0);
    expect(toggleIdx).toBeGreaterThan(barIdx);
  });

  it("legacy theme.css composer bar no longer forces a full-width voice row", () => {
    const block = phoneMediaBlock(themeCss, ".composer-bar {");
    const bar = block.match(/\.composer-bar \{([^}]*)\}/);
    expect(bar![1]).toMatch(/flex-wrap:\s*nowrap\s*;/);
    expect(block).not.toMatch(/\.composer-bar > \.vc \{[^}]*flex:\s*1 0 100%/);
  });

  it("phone textarea floor/cap tightens but keeps the 16px iOS zoom floor", () => {
    const block = phoneMediaBlock(composerShellCss, ".composer-shell-input textarea {");
    expect(block).toMatch(/min-height:\s*36px\s*;/);
    expect(block).toMatch(/max-height:\s*120px\s*;/);
    expect(block).toMatch(/font-size:\s*16px\s*;/);
  });

  it("thread-dock bottom padding tightens on phones", () => {
    const block = phoneMediaBlock(themeCss, ".thread-dock {");
    expect(block).toMatch(/padding:\s*4px 8px 6px\s*;/);
  });

  it("voiceControls compact idle/active rules are scoped to <= 760px and coarse overrides to <= 760px & pointer:coarse", () => {
    const beforeMedia = voiceControlsCss.slice(
      0,
      voiceControlsCss.indexOf("@media"),
    );
    expect(beforeMedia).not.toContain(":has(.vc-recording)");
    const phoneVc = phoneMediaBlock(voiceControlsCss, ".vc.vc-compact");
    expect(phoneVc).toMatch(/\.vc\.vc-compact \.vc-bar \{[^}]*flex-wrap:\s*nowrap\s*;/s);
    expect(phoneVc).toMatch(/\.vc\.vc-compact \.vc-bar \{[^}]*overflow:\s*hidden\s*;/s);
    expect(phoneVc).toMatch(/\.vc\.vc-compact \.vc-btn \.vc-label \{[^}]*display:\s*none\s*;/s);
    expect(voiceControlsCss).toContain("@media (max-width: 720px)");
    const globalCoarse = mediaBlock(voiceControlsCss, "@media (pointer: coarse)");
    expect(globalCoarse).not.toContain(".vc-compact");
    const phoneCoarse = mediaBlock(
      voiceControlsCss,
      "@media (max-width: 760px) and (pointer: coarse)",
    );
    expect(phoneCoarse).toContain(".vc.vc-compact .vc-btn");
    expect(phoneCoarse).toMatch(/min-height:\s*40px/);
    expect(voiceControlsCss.indexOf("@media (max-width: 760px) and (pointer: coarse)")).toBeGreaterThan(
      voiceControlsCss.indexOf("@media (max-width: 760px)"),
    );
  });
});

function makeMockEnv(initial?: {
  innerWidth?: number;
  innerHeight?: number;
  vvHeight?: number;
  vvScale?: number;
  activeElement?: FocusElementLike | null;
}) {
  const listeners = {
    vv: new Map<string, Set<(ev: Event) => void>>(),
    win: new Map<string, Set<(ev: Event) => void>>(),
    doc: new Map<string, Set<(ev: Event) => void>>(),
  };
  const add =
    (map: Map<string, Set<(ev: Event) => void>>) =>
    (type: string, fn: (ev: Event) => void) => {
      let set = map.get(type);
      if (!set) {
        set = new Set();
        map.set(type, set);
      }
      set.add(fn);
    };
  const remove =
    (map: Map<string, Set<(ev: Event) => void>>) =>
    (type: string, fn: (ev: Event) => void) => {
      map.get(type)?.delete(fn);
    };
  const emit = (
    map: Map<string, Set<(ev: Event) => void>>,
    type: string,
    ev: Partial<Event> & { relatedTarget?: FocusElementLike | null } = {},
  ) => {
    for (const fn of map.get(type) ?? []) {
      fn(ev as Event);
    }
  };

  const vv = {
    height: initial?.vvHeight ?? 844,
    scale: initial?.vvScale ?? 1,
    addEventListener: add(listeners.vv),
    removeEventListener: remove(listeners.vv),
  };
  const win: KeyboardWindowLike = {
    innerWidth: initial?.innerWidth ?? 390,
    innerHeight: initial?.innerHeight ?? 844,
    visualViewport: vv,
    addEventListener: add(listeners.win),
    removeEventListener: remove(listeners.win),
  };
  const doc: KeyboardDocumentLike = {
    activeElement: initial?.activeElement ?? null,
    body: { dataset: {} },
    addEventListener: add(listeners.doc),
    removeEventListener: remove(listeners.doc),
  };
  return {
    vv,
    win,
    doc,
    listeners,
    emitVv: (type: string) => emit(listeners.vv, type),
    emitWin: (type: string) => emit(listeners.win, type),
    emitDoc: (type: string, relatedTarget?: FocusElementLike | null) =>
      emit(listeners.doc, type, relatedTarget !== undefined ? { relatedTarget } : {}),
  };
}

describe("Change 3: keyboard-aware bottom tab bar", () => {
  it("isPhoneKeyboardOpen accounts for editable focus, scale, and >140px threshold", () => {
    expect(KBD_OPEN_SHRINK_PX).toBe(140);
    expect(
      isPhoneKeyboardOpen(844, 690, { scale: 1, editableFocused: true }),
    ).toBe(true);
    expect(
      isPhoneKeyboardOpen(844, 844, { scale: 1, editableFocused: true }),
    ).toBe(false);
    expect(
      isPhoneKeyboardOpen(844, 704, { scale: 1, editableFocused: true }),
    ).toBe(false);
    expect(
      isPhoneKeyboardOpen(844, 703, { scale: 1, editableFocused: true }),
    ).toBe(true);
    // Pinch zoom at 1.5x without keyboard: 562.67 * 1.5 = 844 -> false
    expect(
      isPhoneKeyboardOpen(844, 844 / 1.5, { scale: 1.5, editableFocused: true }),
    ).toBe(false);
    // Button focused (non-editable) even with shrink -> false
    expect(
      isPhoneKeyboardOpen(844, 560, { scale: 1, editableFocused: false }),
    ).toBe(false);
  });

  it("isEditableFocusElement accepts text controls and rejects buttons/checkboxes", () => {
    expect(isEditableFocusElement({ tagName: "TEXTAREA" })).toBe(true);
    expect(isEditableFocusElement({ tagName: "INPUT", type: "text" })).toBe(true);
    expect(isEditableFocusElement({ tagName: "DIV", isContentEditable: true })).toBe(true);
    expect(isEditableFocusElement({ tagName: "INPUT", type: "checkbox" })).toBe(false);
    expect(isEditableFocusElement({ tagName: "BUTTON" })).toBe(false);
    expect(isEditableFocusElement({ tagName: "BODY" })).toBe(false);
    expect(isEditableFocusElement(null)).toBe(false);
  });

  it("attachPhoneKeyboardOpen handles pinch-zoom false positive, editable shrink, blur, desktop resize, and unmount", () => {
    const env = makeMockEnv({
      innerWidth: 390,
      innerHeight: 844,
      vvHeight: 562,
      vvScale: 1.5,
      activeElement: { tagName: "BUTTON" },
    });
    const dispose = attachPhoneKeyboardOpen(env.win, env.doc);
    // 1. Pinch zoom 1.5x with a button focused -> must stay unset.
    expect(env.doc.body.dataset.phoneKbdOpen).toBeUndefined();

    // 2. User unzooms, focuses textarea, and keyboard opens -> sets attribute.
    env.vv.scale = 1;
    env.vv.height = 520;
    env.doc.activeElement = { tagName: "TEXTAREA" };
    env.emitDoc("focusin");
    env.emitVv("resize");
    expect(env.doc.body.dataset.phoneKbdOpen).toBe("true");

    // 3. Focus leaves to a non-editable target (blur / focusout) -> cleared.
    env.doc.activeElement = { tagName: "BODY" };
    env.emitDoc("focusout", null);
    expect(env.doc.body.dataset.phoneKbdOpen).toBeUndefined();

    // 4. Re-open keyboard, then transition past 760px desktop breakpoint -> cleared.
    env.doc.activeElement = { tagName: "INPUT", type: "text" };
    env.emitDoc("focusin");
    expect(env.doc.body.dataset.phoneKbdOpen).toBe("true");
    env.win.innerWidth = 1024;
    env.emitWin("resize");
    expect(env.doc.body.dataset.phoneKbdOpen).toBeUndefined();

    // 5. Re-open on phone, then unmount -> attribute removed and all listeners cleaned.
    env.win.innerWidth = 390;
    env.emitWin("resize");
    expect(env.doc.body.dataset.phoneKbdOpen).toBe("true");
    dispose();
    expect(env.doc.body.dataset.phoneKbdOpen).toBeUndefined();
    for (const group of Object.values(env.listeners)) {
      for (const set of group.values()) {
        expect(set.size).toBe(0);
      }
    }
  });

  it("appShell.css slides the tab bar out only while the attribute is set", () => {
    const block = phoneMediaBlock(appShellCss, '[data-phone-kbd-open="true"]');
    const tabs = block.match(
      /body\[data-phone-kbd-open="true"\] \.mobile-bottom-tabs \{([^}]*)\}/,
    );
    expect(tabs).not.toBeNull();
    expect(tabs![1]).toMatch(/transform:\s*translateY\(100%\)\s*;/);
    expect(tabs![1]).toMatch(/pointer-events:\s*none\s*;/);
    const body = block.match(
      /body\[data-phone-kbd-open="true"\] \.app-body \{([^}]*)\}/,
    );
    expect(body).not.toBeNull();
    expect(body![1]).toMatch(/padding-bottom:\s*0\s*;/);
  });

  it("zero hardcoded hex/rgb colors in the touched CSS", () => {
    for (const [name, css] of [
      ["appShell.css", appShellCss],
      ["composerShell.css", composerShellCss],
      ["voiceControls.css", voiceControlsCss],
    ] as const) {
      const bare = css.replace(/\/\*[\s\S]*?\*\//g, "");
      expect(bare, name).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
      expect(bare, name).not.toMatch(/\brgba?\(/i);
    }
  });
});
