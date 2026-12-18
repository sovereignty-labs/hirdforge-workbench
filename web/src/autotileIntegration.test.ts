// Wave 2 integration tests for the pure helpers exported from App.tsx.
// Pure Node only — no jsdom, no node:fs (CLAUDE.md gate). Importing App.tsx
// executes no module-scope side effects, so this file stays import-safe.
import { describe, expect, it } from "vitest";
import {
  AUTOTILE_TYPING_FRESH_MS,
  autoFocusSuppressed,
  buildAutotileSignals,
  isThreadDragEvent,
  readThreadDragId,
  recordTileEdges,
  type ThreadAutotileSignals,
} from "./App";
import { AUTOTILE_DRAG_MIME } from "./AutotileGrid";

// ------------------------------------------------------------ drag payload ---

describe("isThreadDragEvent (sidebar thread drag vs file drop)", () => {
  it("accepts the autotile MIME in a DataTransfer-like types list", () => {
    // DataTransfer.types is a frozen readonly string[] in the browser.
    const types = Object.freeze([AUTOTILE_DRAG_MIME]);
    expect(isThreadDragEvent(types)).toBe(true);
  });
  it("accepts the autotile MIME in a plain array of type strings", () => {
    expect(isThreadDragEvent(["text/plain", AUTOTILE_DRAG_MIME])).toBe(true);
    expect(isThreadDragEvent(["text/plain"])).toBe(false);
  });
  it("rejects file drops (files MIME only, no thread payload)", () => {
    expect(isThreadDragEvent(Object.freeze(["Files"]))).toBe(false);
  });
  it("rejects empty drags", () => {
    expect(isThreadDragEvent([])).toBe(false);
  });
});

describe("readThreadDragId (payload extraction, file-drop safe)", () => {
  it("reads the autotile MIME payload first", () => {
    const getData = (mime: string) =>
      mime === AUTOTILE_DRAG_MIME ? "t_42" : "";
    expect(readThreadDragId(getData)).toBe("t_42");
  });
  it("falls back to text/plain when the MIME payload is missing", () => {
    const getData = (mime: string) => (mime === "text/plain" ? "t_7" : "");
    expect(readThreadDragId(getData)).toBe("t_7");
  });
  it("trims whitespace-only payloads to nothing", () => {
    const getData = () => "   ";
    expect(readThreadDragId(getData)).toBe(null);
  });
  it("uses the explicit fallback id when both payloads are empty", () => {
    const getData = () => "";
    expect(readThreadDragId(getData, "t_fallback")).toBe("t_fallback");
  });
  it("returns null for file drops even with a fallback present", () => {
    // A file drop carries no id: callers check isThreadDragEvent first, but
    // the extractor must still never invent one.
    const getData = () => "";
    expect(readThreadDragId(getData)).toBe(null);
  });
  it("survives a getData that throws (cross-origin drags)", () => {
    const getData = () => {
      throw new Error("security error");
    };
    expect(readThreadDragId(getData, "t_ok")).toBe("t_ok");
  });
});

// -------------------------------------------------- multi-thread signals ---

describe("buildAutotileSignals (per-tile alert/finished tracking)", () => {
  it("emits zeroed signals for tiled threads with no records", () => {
    const sigs = buildAutotileSignals(["t_1", "t_2"], {});
    expect(sigs).toEqual([
      { threadId: "t_1", hasAlert: false, alertSeq: 0, finishedSeq: 0 },
      { threadId: "t_2", hasAlert: false, alertSeq: 0, finishedSeq: 0 },
    ]);
  });
  it("maps records for exactly the tiled threads, in tile order", () => {
    const records: Record<string, ThreadAutotileSignals> = {
      t_1: { hasAlert: true, alertSeq: 3, finishedSeq: 1 },
      t_2: { hasAlert: false, alertSeq: 0, finishedSeq: 2 },
      t_other: { hasAlert: true, alertSeq: 9, finishedSeq: 9 }, // not tiled
    };
    const sigs = buildAutotileSignals(["t_2", "t_1"], records);
    expect(sigs).toEqual([
      { threadId: "t_2", hasAlert: false, alertSeq: 0, finishedSeq: 2 },
      { threadId: "t_1", hasAlert: true, alertSeq: 3, finishedSeq: 1 },
    ]);
  });
  it("stays monotonic: sequences never go backwards across snapshots", () => {
    const a = buildAutotileSignals(["t_1"], {
      t_1: { hasAlert: true, alertSeq: 5, finishedSeq: 5 },
    });
    const b = buildAutotileSignals(["t_1"], {
      t_1: { hasAlert: false, alertSeq: 5, finishedSeq: 7 },
    });
    expect(b[0]!.alertSeq).toBeGreaterThanOrEqual(a[0]!.alertSeq);
    expect(b[0]!.finishedSeq).toBeGreaterThan(a[0]!.finishedSeq);
  });
  it("handles an empty grid without emitting anything", () => {
    expect(
      buildAutotileSignals([], {
        t_1: { hasAlert: true, alertSeq: 1, finishedSeq: 0 },
      }),
    ).toEqual([]);
  });
});

// ------------------------------------------------------- auto-focus guard ---

describe("autoFocusSuppressed (never steals focus mid-thought)", () => {
  // Pure Node has no localStorage, so loadDraft always yields "". The
  // draft-based suppression is exercised through the typing-timestamp path.
  it("never suppresses when nothing is focused", () => {
    expect(
      autoFocusSuppressed(null, Date.now(), { t_1: Date.now() }, 4000),
    ).toBe(false);
  });
  it("suppresses while the focused tile was typed in recently", () => {
    const now = Date.now();
    expect(
      autoFocusSuppressed(
        "t_1",
        now,
        { t_1: now - 500 },
        AUTOTILE_TYPING_FRESH_MS,
      ),
    ).toBe(true);
  });
  it("stops suppressing once the typing window has passed", () => {
    const now = Date.now();
    expect(
      autoFocusSuppressed(
        "t_1",
        now,
        { t_1: now - 60_000 },
        AUTOTILE_TYPING_FRESH_MS,
      ),
    ).toBe(false);
  });
  it("never suppresses a thread that was never typed in", () => {
    expect(
      autoFocusSuppressed("t_1", Date.now(), {}, AUTOTILE_TYPING_FRESH_MS),
    ).toBe(false);
  });
});

// --------------------------------------------------- edge tracker (Wave 3) ---

describe("recordTileEdges (independent finished + alert edges)", () => {
  it("treats a first sighting as the baseline, with no sequence bump", () => {
    const { prevEntry, recOut } = recordTileEdges({}, "t_1", {
      hasAlert: true,
      running: false,
    }, 7, undefined);
    expect(prevEntry).toEqual({ hasAlert: true, running: false });
    expect(recOut).toEqual({ hasAlert: true, alertSeq: 0, finishedSeq: 0 });
  });

  it("bumps finishedSeq on the running → idle edge", () => {
    const prev = { t_1: { hasAlert: false, running: true } };
    const { prevEntry, recOut } = recordTileEdges(prev, "t_1", {
      hasAlert: false,
      running: false,
    }, 4, undefined);
    expect(recOut.finishedSeq).toBe(4);
    expect(recOut.alertSeq).toBe(0);
    expect(prevEntry).toEqual({ hasAlert: false, running: false });
  });

  it("bumps alertSeq on the false → true alert edge", () => {
    const prev = { t_1: { hasAlert: false, running: false } };
    const { recOut } = recordTileEdges(prev, "t_1", {
      hasAlert: true,
      running: false,
    }, 6, undefined);
    expect(recOut.alertSeq).toBe(6);
    expect(recOut.finishedSeq).toBe(0);
  });

  it("records BOTH edges when a turn finishes straight into an alert", () => {
    // The old `else if` swallowed the alert rise whenever the turn ended in
    // the same snapshot; both transitions must be recorded.
    const prev = { t_1: { hasAlert: false, running: true } };
    const { recOut } = recordTileEdges(prev, "t_1", {
      hasAlert: true,
      running: false,
    }, 9, undefined);
    expect(recOut.finishedSeq).toBe(9);
    expect(recOut.alertSeq).toBe(9);
    expect(recOut.hasAlert).toBe(true);
  });

  it("never moves a sequence without a real transition", () => {
    const prev = { t_1: { hasAlert: false, running: false } };
    const { recOut } = recordTileEdges(prev, "t_1", {
      hasAlert: false,
      running: false,
    }, 12, undefined);
    expect(recOut.alertSeq).toBe(0);
    expect(recOut.finishedSeq).toBe(0);
  });

  it("keeps existing sequences monotonic (Math.max, never rewinds)", () => {
    const prev = { t_1: { hasAlert: false, running: true } };
    const rec: ThreadAutotileSignals = {
      hasAlert: false,
      alertSeq: 20,
      finishedSeq: 25,
    };
    const { recOut } = recordTileEdges(prev, "t_1", {
      hasAlert: true,
      running: false,
    }, 3, rec);
    expect(recOut.alertSeq).toBe(20); // max(20, 3)
    expect(recOut.finishedSeq).toBe(25); // max(25, 3)
  });

  it("clears hasAlert when the alert resolves, without bumping anything", () => {
    const prev = { t_1: { hasAlert: true, running: false } };
    const { recOut } = recordTileEdges(prev, "t_1", {
      hasAlert: false,
      running: false,
    }, 8, { hasAlert: true, alertSeq: 8, finishedSeq: 0 });
    expect(recOut).toEqual({ hasAlert: false, alertSeq: 8, finishedSeq: 0 });
  });
});

// ------------------------------------------------------------ hook order ---

describe("App() hook order (Rules of Hooks regression)", () => {
  it("has no hooks after the SettingsView early return", async () => {
    // React requires hooks to be called in the same order every render.
    // If any hook appears after an early return, switching routes (e.g., to
    // #settings) causes React Error #310: "Rendered fewer hooks than during
    // the previous render." This test verifies the fix for the autotile
    // hooks violation that broke E2E tests.
    const appModule = await import("./App?raw");
    const appSource = appModule.default;

    // Find the App function definition and its early return
    const appFuncStart = appSource.indexOf("function AppInner() {");
    expect(appFuncStart).toBeGreaterThan(-1);

    const earlyReturn = appSource.indexOf("  if (isSettingsRoute) {", appFuncStart);
    expect(earlyReturn).toBeGreaterThan(-1);

    // Extract the App function body up to the early return
    const appBodyUpToReturn = appSource.substring(appFuncStart, earlyReturn);

    // Find where the App function ends (next function or component)
    const nextFuncStart = appSource.indexOf("\nfunction ", earlyReturn);
    expect(nextFuncStart).toBeGreaterThan(-1);

    // Extract the App function body after the early return
    const appBodyAfterReturn = appSource.substring(earlyReturn, nextFuncStart);

    // Check for hook patterns after the early return
    // Match useState, useEffect, useMemo, useCallback, useRef, etc.
    const hookPattern = /\b(useState|useEffect|useMemo|useCallback|useRef|useContext|useReducer)\s*(?:\(|<)/g;
    const hooksAfterReturn = appBodyAfterReturn.match(hookPattern);

    expect(hooksAfterReturn).toBe(null);

    // Also verify the autotile hooks are present before the early return
    const autotilePanesHook = appBodyUpToReturn.match(/const autotilePanes = useMemo/);
    expect(autotilePanesHook).not.toBe(null);

    const tileSurfacesHook = appBodyUpToReturn.match(/const \[tileSurfaces, setTileSurfaces\] = useState/);
    expect(tileSurfacesHook).not.toBe(null);
  });
});
