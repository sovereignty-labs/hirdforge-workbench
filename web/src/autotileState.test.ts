import { describe, expect, it } from "vitest";
import {
  AUTOTILE_STORAGE_KEY,
  MAX_AUTOTILE_PANES,
  addTile,
  computeGridLayout,
  defaultAutotileState,
  enterTiledWithPair,
  exitTiledMode,
  focusTile,
  focusTileByIndex,
  loadAutotileState,
  normalizeAutotileState,
  pickAutoFocusTarget,
  pruneMissingTiles,
  removeTile,
  saveAutotileState,
  setAutoFocus,
  toggleZoomTile,
  type AutotileSignal,
  type AutotileState,
} from "./autotileState";

function tiled(ids: string[]): AutotileState {
  return { tileIds: [...ids], focusedId: ids[0] ?? null, zoomedId: null, autoFocus: true };
}

function signal(threadId: string, over: Partial<AutotileSignal> = {}): AutotileSignal {
  return { threadId, hasAlert: false, alertSeq: 0, finishedSeq: 0, ...over };
}

describe("autotile constants", () => {
  it("caps panes at 8 and versions the storage key", () => {
    expect(MAX_AUTOTILE_PANES).toBe(8);
    expect(AUTOTILE_STORAGE_KEY).toBe("wb.autotile.v1");
  });
  it("defaultAutotileState is empty with auto-focus on", () => {
    expect(defaultAutotileState()).toEqual({
      tileIds: [],
      focusedId: null,
      zoomedId: null,
      autoFocus: true,
    });
  });
});

describe("computeGridLayout", () => {
  it("single tile or zoom takes the whole canvas", () => {
    expect(computeGridLayout(0, false)).toEqual({ cols: 1, rows: 1, className: "cols-1" });
    expect(computeGridLayout(1, false)).toEqual({ cols: 1, rows: 1, className: "cols-1" });
    expect(computeGridLayout(5, true)).toEqual({ cols: 1, rows: 1, className: "cols-1" });
  });
  it("pairs side by side", () => {
    expect(computeGridLayout(2, false)).toEqual({ cols: 2, rows: 1, className: "cols-2" });
  });
  it("3 and 4 tiles are a 2x2", () => {
    expect(computeGridLayout(3, false).className).toBe("cols-4");
    expect(computeGridLayout(4, false)).toEqual({ cols: 2, rows: 2, className: "cols-4" });
  });
  it("5 and 6 tiles are 3x2", () => {
    expect(computeGridLayout(5, false)).toEqual({ cols: 3, rows: 2, className: "cols-6" });
    expect(computeGridLayout(6, false).className).toBe("cols-6");
  });
  it("7 and 8 tiles are 4x2", () => {
    expect(computeGridLayout(7, false)).toEqual({ cols: 4, rows: 2, className: "cols-8" });
    expect(computeGridLayout(8, false).className).toBe("cols-8");
  });
});

describe("enterTiledWithPair", () => {
  it("seeds the pair from the source thread and focuses the drop target", () => {
    const res = enterTiledWithPair(defaultAutotileState(), "t1", "t2");
    expect(res.status).toBe("added");
    expect(res.state.tileIds).toEqual(["t1", "t2"]);
    expect(res.state.focusedId).toBe("t2");
    expect(res.state.zoomedId).toBeNull();
  });
  it("never tiles the same thread twice when dropping onto itself", () => {
    const res = enterTiledWithPair(tiled(["t1", "t2"]), "t1", "t1");
    expect(res.status).toBe("duplicate");
    expect(res.state.tileIds).toEqual(["t1", "t2"]);
    expect(res.state.focusedId).toBe("t1");
  });
  it("falls back to addTile when there is no distinct source", () => {
    const res = enterTiledWithPair(defaultAutotileState(), null, "t1");
    expect(res.status).toBe("added");
    expect(res.state.tileIds).toEqual(["t1"]);
    expect(res.state.focusedId).toBe("t1");
  });
  it("delegates to addTile once more than one tile is open", () => {
    const res = enterTiledWithPair(tiled(["t1", "t2", "t3"]), "t1", "t9");
    expect(res.status).toBe("added");
    expect(res.state.tileIds).toEqual(["t1", "t2", "t3", "t9"]);
    expect(res.state.focusedId).toBe("t9");
  });
  it("rejects an empty drop target", () => {
    const res = enterTiledWithPair(tiled(["t1"]), "t1", "   ");
    expect(res.status).toBe("duplicate");
    expect(res.state.tileIds).toEqual(["t1"]);
  });
});

describe("addTile", () => {
  it("appends, focuses, and clears any zoom", () => {
    const start: AutotileState = { ...tiled(["t1"]), zoomedId: "t1" };
    const res = addTile(start, "t2");
    expect(res.status).toBe("added");
    expect(res.state.tileIds).toEqual(["t1", "t2"]);
    expect(res.state.focusedId).toBe("t2");
    expect(res.state.zoomedId).toBeNull();
  });
  it("refuses a duplicate thread and focuses the existing pane", () => {
    const start: AutotileState = { ...tiled(["t1", "t2"]), zoomedId: "t1" };
    const res = addTile(start, "t1");
    expect(res.status).toBe("duplicate");
    expect(res.state.tileIds).toEqual(["t1", "t2"]);
    expect(res.state.focusedId).toBe("t1");
    expect(res.state.zoomedId).toBeNull();
  });
  it("is full at MAX_AUTOTILE_PANES and leaves state untouched", () => {
    const full = tiled(["1", "2", "3", "4", "5", "6", "7", "8"]);
    const res = addTile(full, "9");
    expect(res.status).toBe("full");
    expect(res.state).toBe(full);
  });
  it("rejects blank thread IDs", () => {
    const start = tiled(["t1"]);
    const res = addTile(start, "  ");
    expect(res.status).toBe("duplicate");
    expect(res.state.tileIds).toEqual(["t1"]);
  });
});

describe("removeTile", () => {
  it("collapses to a clean single-stream state", () => {
    const res = removeTile(tiled(["t1", "t2"]), "t1");
    expect(res.tileIds).toEqual(["t2"]);
    expect(res.focusedId).toBe("t2");
    expect(res.zoomedId).toBeNull();
  });
  it("shifts focus to the nearest remaining pane", () => {
    const res = removeTile(tiled(["t1", "t2", "t3"]), "t1");
    expect(res.tileIds).toEqual(["t2", "t3"]);
    expect(res.focusedId).toBe("t2");
  });
  it("collapses to empty when the last pane goes", () => {
    const res = removeTile(tiled(["t1"]), "t1");
    expect(res.tileIds).toEqual([]);
    expect(res.focusedId).toBeNull();
  });
  it("keeps focus when an unfocused pane is removed", () => {
    const res = removeTile(tiled(["t1", "t2", "t3"]), "t2");
    expect(res.focusedId).toBe("t1");
  });
  it("clears a zoom on the removed pane", () => {
    const start: AutotileState = { ...tiled(["t1", "t2", "t3"]), zoomedId: "t2" };
    expect(removeTile(start, "t2").zoomedId).toBeNull();
  });
  it("preserves the autoFocus toggle", () => {
    const start = setAutoFocus(tiled(["t1", "t2"]), false);
    expect(removeTile(start, "t1").autoFocus).toBe(false);
  });
});

describe("focus helpers", () => {
  it("focusTile only moves onto a known tile", () => {
    const start = tiled(["t1", "t2"]);
    expect(focusTile(start, "t2").focusedId).toBe("t2");
    expect(focusTile(start, "nope")).toBe(start);
  });
  it("focusTileByIndex is 1-based and ignores out-of-range", () => {
    const start = tiled(["t1", "t2", "t3"]);
    expect(focusTileByIndex(start, 1).focusedId).toBe("t1");
    expect(focusTileByIndex(start, 3).focusedId).toBe("t3");
    expect(focusTileByIndex(start, 0)).toBe(start);
    expect(focusTileByIndex(start, 9)).toBe(start);
  });
});

describe("toggleZoomTile", () => {
  it("zooms a tiled pane and un-zooms on a second call", () => {
    const start = tiled(["t1", "t2"]);
    const zoomed = toggleZoomTile(start, "t2");
    expect(zoomed.zoomedId).toBe("t2");
    expect(toggleZoomTile(zoomed, "t2").zoomedId).toBeNull();
  });
  it("ignores unknown panes", () => {
    const start = tiled(["t1"]);
    expect(toggleZoomTile(start, "nope")).toBe(start);
  });
});

describe("setAutoFocus / exitTiledMode", () => {
  it("toggles the auto-focus flag", () => {
    expect(setAutoFocus(defaultAutotileState(), false).autoFocus).toBe(false);
    expect(setAutoFocus(defaultAutotileState(), true).autoFocus).toBe(true);
  });
  it("exitTiledMode keeps focus and autoFocus, drops panes and zoom", () => {
    const start: AutotileState = { ...tiled(["t1", "t2"]), zoomedId: "t1", autoFocus: false };
    expect(exitTiledMode(start)).toEqual({
      tileIds: [],
      focusedId: "t1",
      zoomedId: null,
      autoFocus: false,
    });
  });
});

describe("pruneMissingTiles", () => {
  it("drops deleted threads and re-settles focus", () => {
    const start = tiled(["t1", "t2", "t3"]);
    const res = pruneMissingTiles(start, new Set(["t2", "t3"]));
    expect(res.tileIds).toEqual(["t2", "t3"]);
    expect(res.focusedId).toBe("t2");
  });
  it("clears a zoom whose thread vanished", () => {
    const start: AutotileState = { ...tiled(["t1", "t2"]), zoomedId: "t1" };
    expect(pruneMissingTiles(start, new Set(["t2"])).zoomedId).toBeNull();
  });
  it("returns the same object when nothing is missing", () => {
    const start = tiled(["t1", "t2"]);
    expect(pruneMissingTiles(start, new Set(["t1", "t2"]))).toBe(start);
  });
  it("collapses to empty when every thread is gone", () => {
    const res = pruneMissingTiles(tiled(["t1", "t2"]), new Set(["other"]));
    expect(res.tileIds).toEqual([]);
    expect(res.focusedId).toBeNull();
  });
});

describe("pickAutoFocusTarget", () => {
  const base: AutotileState = tiled(["t1", "t2", "t3"]);
  const opts = { composerHasText: false, isUserTyping: false, lastHandledAlertSeq: 0, lastHandledFinishedSeq: 0 };

  it("returns null when auto-focus is off, the composer is busy, or typing", () => {
    const signals = [signal("t2", { hasAlert: true, alertSeq: 5 })];
    expect(pickAutoFocusTarget({ ...base, autoFocus: false }, signals, opts)).toBeNull();
    expect(pickAutoFocusTarget(base, signals, { ...opts, composerHasText: true })).toBeNull();
    expect(pickAutoFocusTarget(base, signals, { ...opts, isUserTyping: true })).toBeNull();
  });
  it("returns null with a single pane", () => {
    const single = tiled(["t1"]);
    expect(pickAutoFocusTarget(single, [signal("t1", { hasAlert: true, alertSeq: 3 })], opts)).toBeNull();
  });
  it("prefers the newest alert over a finished turn", () => {
    const signals = [
      signal("t2", { finishedSeq: 9 }),
      signal("t3", { hasAlert: true, alertSeq: 4 }),
    ];
    expect(pickAutoFocusTarget(base, signals, opts)).toEqual({
      threadId: "t3",
      reason: "alert",
      seq: 4,
    });
  });
  it("falls back to the newest finished turn", () => {
    const signals = [signal("t2", { finishedSeq: 3 }), signal("t3", { finishedSeq: 7 })];
    expect(pickAutoFocusTarget(base, signals, opts)).toEqual({
      threadId: "t3",
      reason: "finished",
      seq: 7,
    });
  });
  it("ignores already-handled sequences", () => {
    const signals = [signal("t2", { finishedSeq: 3 })];
    expect(
      pickAutoFocusTarget(base, signals, { ...opts, lastHandledFinishedSeq: 3 }),
    ).toBeNull();
  });
  it("never targets the focused pane or untiled threads", () => {
    const start: AutotileState = { ...base, focusedId: "t2" };
    expect(
      pickAutoFocusTarget(start, [signal("t2", { hasAlert: true, alertSeq: 2 })], opts),
    ).toBeNull();
    expect(
      pickAutoFocusTarget(start, [signal("outsider", { hasAlert: true, alertSeq: 2 })], opts),
    ).toBeNull();
  });
  it("skips an alert on the focused pane and takes the next alert", () => {
    const start: AutotileState = { ...base, focusedId: "t2" };
    const signals = [
      signal("t2", { hasAlert: true, alertSeq: 8 }),
      signal("t3", { hasAlert: true, alertSeq: 2 }),
    ];
    expect(pickAutoFocusTarget(start, signals, opts)).toEqual({
      threadId: "t3",
      reason: "alert",
      seq: 2,
    });
  });
});

describe("normalizeAutotileState", () => {
  it("dedupes and caps tile IDs", () => {
    const res = normalizeAutotileState({
      tileIds: ["a", "a", "b", "c", "d", "e", "f", "g", "h", "i"],
      focusedId: "b",
      zoomedId: "c",
      autoFocus: true,
    });
    expect(res.tileIds).toEqual(["a", "b", "c", "d", "e", "f", "g", "h"]);
    expect(res.focusedId).toBe("b");
    expect(res.zoomedId).toBe("c");
  });
  it("drops focus/zoom that are not tiled", () => {
    const res = normalizeAutotileState({ tileIds: ["a"], focusedId: "ghost", zoomedId: "ghost" });
    expect(res.focusedId).toBe("a");
    expect(res.zoomedId).toBeNull();
  });
  it("falls back to defaults for junk", () => {
    expect(normalizeAutotileState(null)).toEqual(defaultAutotileState());
    expect(normalizeAutotileState("nope")).toEqual(defaultAutotileState());
    expect(normalizeAutotileState({ tileIds: "nope" }).tileIds).toEqual([]);
  });
});

describe("loadAutotileState / saveAutotileState", () => {
  // Pure Node has no localStorage: both helpers must degrade, never throw.
  it("loadAutotileState returns the default state without storage", () => {
    expect(loadAutotileState()).toEqual(defaultAutotileState());
  });
  it("saveAutotileState no-ops without storage", () => {
    expect(() => saveAutotileState(tiled(["t1", "t2"]))).not.toThrow();
  });
  it("round-trips through a stubbed storage", () => {
    const store = new Map<string, string>();
    const stub: Storage = {
      clear: () => store.clear(),
      getItem: (k: string) => store.get(k) ?? null,
      key: (i: number) => [...store.keys()][i] ?? null,
      removeItem: (k: string) => void store.delete(k),
      setItem: (k: string, v: string) => void store.set(k, v),
      get length() {
        return store.size;
      },
    };
    (globalThis as { localStorage?: Storage }).localStorage = stub;
    try {
      saveAutotileState({ ...tiled(["t1", "t2", "t2"]), focusedId: "ghost", zoomedId: "t2" });
      expect(store.get(AUTOTILE_STORAGE_KEY)).toBeTruthy();
      const loaded = loadAutotileState();
      expect(loaded.tileIds).toEqual(["t1", "t2"]);
      expect(loaded.focusedId).toBe("t1");
      expect(loaded.zoomedId).toBe("t2");
    } finally {
      delete (globalThis as { localStorage?: Storage }).localStorage;
    }
  });
  it("survives corrupt JSON and a throwing storage", () => {
    const broken: Storage = {
      clear: () => undefined,
      getItem: () => "{not json",
      key: () => null,
      removeItem: () => undefined,
      setItem: () => {
        throw new Error("quota");
      },
      get length() {
        return 1;
      },
    };
    (globalThis as { localStorage?: Storage }).localStorage = broken;
    try {
      expect(loadAutotileState()).toEqual(defaultAutotileState());
      expect(() => saveAutotileState(tiled(["t1"]))).not.toThrow();
    } finally {
      delete (globalThis as { localStorage?: Storage }).localStorage;
    }
  });
});
