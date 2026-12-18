import { describe, expect, it } from "vitest";
import {
  MAX_TOMTE_STAGE,
  TOMTE_DRAG_MIME,
  TOMTE_STAGE_STORAGE_KEY,
  addTomteToStage,
  computeTomteStageLayout,
  defaultTomteStageState,
  enterTomteStageWithPair,
  focusStageIndex,
  focusStageTomte,
  formatStageCountLabel,
  loadTomteStageState,
  normalizeTomteStageState,
  pruneMissingTomtes,
  removeTomteFromStage,
  saveTomteStageState,
  setStageAutoFocus,
  toggleZoomStageTomte,
  type TomteStageState,
} from "./tomteStageState";

function staged(ids: string[]): TomteStageState {
  return { stageIds: [...ids], focusedId: ids[0] ?? null, zoomedId: null, autoFocus: true };
}

describe("tomte stage constants", () => {
  it("caps the stage at 8 tiles and versions the storage key", () => {
    expect(MAX_TOMTE_STAGE).toBe(8);
    expect(TOMTE_STAGE_STORAGE_KEY).toBe("wb.tomteStage.v1");
  });
  it("names the drag MIME distinctly from the thread MIME", () => {
    expect(TOMTE_DRAG_MIME).toBe("application/x-workbench-tomte");
    expect(TOMTE_DRAG_MIME).not.toBe("application/x-workbench-thread");
  });
  it("defaultTomteStageState is empty with auto-focus on", () => {
    expect(defaultTomteStageState()).toEqual({
      stageIds: [],
      focusedId: null,
      zoomedId: null,
      autoFocus: true,
    });
  });
});

describe("computeTomteStageLayout", () => {
  it("single tile or zoom takes the whole stage", () => {
    expect(computeTomteStageLayout(0, false)).toEqual({
      cols: 1,
      rows: 1,
      className: "cols-1",
      label: "Single",
    });
    expect(computeTomteStageLayout(1, false)).toEqual({
      cols: 1,
      rows: 1,
      className: "cols-1",
      label: "Single",
    });
    expect(computeTomteStageLayout(5, true).className).toBe("cols-1");
    expect(computeTomteStageLayout(8, true).label).toBe("Single");
  });
  it("pairs side by side", () => {
    expect(computeTomteStageLayout(2, false)).toEqual({
      cols: 2,
      rows: 1,
      className: "cols-2",
      label: "2×1",
    });
  });
  it("3 tiles are a clean 3x1 row", () => {
    expect(computeTomteStageLayout(3, false)).toEqual({
      cols: 3,
      rows: 1,
      className: "cols-3",
      label: "3×1",
    });
  });
  it("4 tiles are a 2x2", () => {
    expect(computeTomteStageLayout(4, false)).toEqual({
      cols: 2,
      rows: 2,
      className: "cols-4",
      label: "2×2",
    });
  });
  it("5 and 6 tiles are 3x2", () => {
    expect(computeTomteStageLayout(5, false)).toEqual({
      cols: 3,
      rows: 2,
      className: "cols-6",
      label: "3×2",
    });
    expect(computeTomteStageLayout(6, false).label).toBe("3×2");
  });
  it("7 and 8 tiles are 4x2", () => {
    expect(computeTomteStageLayout(7, false)).toEqual({
      cols: 4,
      rows: 2,
      className: "cols-8",
      label: "4×2",
    });
    expect(computeTomteStageLayout(8, false).label).toBe("4×2");
  });
});

describe("addTomteToStage", () => {
  it("appends a new tile, focuses it, and clears any zoom", () => {
    const before: TomteStageState = { ...staged(["t1"]), zoomedId: "t1" };
    const r = addTomteToStage(before, "t2");
    expect(r.status).toBe("added");
    expect(r.state.stageIds).toEqual(["t1", "t2"]);
    expect(r.state.focusedId).toBe("t2");
    expect(r.state.zoomedId).toBeNull();
    expect(r.flashId).toBe("t2");
    // Pure: the input state is untouched.
    expect(before.stageIds).toEqual(["t1"]);
  });
  it("refuses duplicates: focuses the existing tile, never stages twice", () => {
    const r = addTomteToStage(staged(["t1", "t2"]), "t1");
    expect(r.status).toBe("already_staged");
    expect(r.state.stageIds).toEqual(["t1", "t2"]);
    expect(r.state.focusedId).toBe("t1");
    expect(r.flashId).toBe("t1");
  });
  it("un-zooms the duplicate target so the operator sees it", () => {
    const before: TomteStageState = { ...staged(["t1"]), zoomedId: "t2" };
    const r = addTomteToStage(before, "t2");
    expect(r.state.zoomedId).toBeNull();
    expect(r.state.focusedId).toBe("t2");
  });
  it("caps the stage at MAX_TOMTE_STAGE tiles", () => {
    const ids = ["t1", "t2", "t3", "t4", "t5", "t6", "t7", "t8"];
    const r = addTomteToStage(staged(ids), "t9");
    expect(r.status).toBe("full");
    expect(r.state.stageIds).toHaveLength(8);
    expect(r.flashId).toBeNull();
  });
  it("trims and rejects blank IDs without mutating state", () => {
    expect(addTomteToStage(defaultTomteStageState(), "   ").status).toBe("already_staged");
    expect(addTomteToStage(defaultTomteStageState(), "").flashId).toBeNull();
    expect(addTomteToStage(defaultTomteStageState(), 42 as unknown as string).status).toBe(
      "already_staged",
    );
    expect(addTomteToStage(staged(["t1"]), "  t1  ").status).toBe("already_staged");
  });
});

describe("removeTomteFromStage", () => {
  it("shifts focus to the nearest remaining tile", () => {
    const r = removeTomteFromStage(staged(["t1", "t2", "t3"]), "t1");
    expect(r.stageIds).toEqual(["t2", "t3"]);
    expect(r.focusedId).toBe("t2");
    expect(r.zoomedId).toBeNull();
  });
  it("keeps focus on an unrelated focused tile", () => {
    const before: TomteStageState = { ...staged(["t1", "t2", "t3"]), focusedId: "t3" };
    const r = removeTomteFromStage(before, "t1");
    expect(r.focusedId).toBe("t3");
  });
  it("a 2→1 removal collapses to empty (single-stream, no stuck 1-tile)", () => {
    const r = removeTomteFromStage(staged(["t1", "t2"]), "t1");
    expect(r.stageIds).toEqual([]);
    expect(r.focusedId).toBeNull();
    expect(r.zoomedId).toBeNull();
  });
  it("clears zoom only when the zoomed tile is removed", () => {
    const before: TomteStageState = { ...staged(["t1", "t2", "t3"]), zoomedId: "t2" };
    expect(removeTomteFromStage(before, "t1").zoomedId).toBe("t2");
    expect(removeTomteFromStage(before, "t2").zoomedId).toBeNull();
  });
  it("empties cleanly when the last tile is removed", () => {
    const r = removeTomteFromStage(staged(["t1"]), "t1");
    expect(r).toEqual({ stageIds: [], focusedId: null, zoomedId: null, autoFocus: true });
  });
});

describe("enterTomteStageWithPair", () => {
  it("seeds the pair [selected, dropped] from a single-view stage", () => {
    const before = defaultTomteStageState();
    const r = enterTomteStageWithPair(before, "t1", "t2");
    expect(r.status).toBe("added");
    expect(r.state.stageIds).toEqual(["t1", "t2"]);
    expect(r.state.focusedId).toBe("t2");
    expect(r.flashId).toBe("t2");
    expect(before.stageIds).toEqual([]);
  });
  it("never pairs the dropped Tomte with itself", () => {
    const before = defaultTomteStageState();
    const r = enterTomteStageWithPair(before, "t2", "t2");
    expect(r.state.stageIds).toEqual(["t2"]);
    expect(r.state.focusedId).toBe("t2");
  });
  it("stages the dropped Tomte alone when nothing is selected", () => {
    const r = enterTomteStageWithPair(defaultTomteStageState(), null, "t2");
    expect(r.state.stageIds).toEqual(["t2"]);
    expect(r.state.focusedId).toBe("t2");
  });
  it("an already-staged target is focused, never duplicated", () => {
    const before = staged(["t1", "t2"]);
    const r = enterTomteStageWithPair(before, "t1", "t2");
    expect(r.status).toBe("already_staged");
    expect(r.state.stageIds).toEqual(["t1", "t2"]);
    expect(r.state.focusedId).toBe("t2");
  });
  it("respects the 8-tile cap: a full stage refuses a fresh pair", () => {
    const ids = ["t1", "t2", "t3", "t4", "t5", "t6", "t7", "t8"];
    const r = enterTomteStageWithPair(staged(ids), "t9", "t10");
    expect(r.status).toBe("full");
    expect(r.state.stageIds).toHaveLength(8);
    expect(r.flashId).toBeNull();
  });
  it("falls back to a plain add when the source is already a tile", () => {
    const before = staged(["t1", "t2", "t3", "t4", "t5", "t6"]);
    const r = enterTomteStageWithPair(before, "t1", "t9");
    expect(r.status).toBe("added");
    expect(r.state.stageIds).toEqual(["t1", "t2", "t3", "t4", "t5", "t6", "t9"]);
  });
});

describe("focusStageTomte / focusStageIndex", () => {
  it("focuses a known tile and ignores unknown ones", () => {
    const s = staged(["t1", "t2"]);
    expect(focusStageTomte(s, "t2").focusedId).toBe("t2");
    expect(focusStageTomte(s, "nope")).toBe(s);
    expect(focusStageTomte(s, "t1")).toBe(s); // already focused
  });
  it("focus by 1-based index; out-of-range is a no-op", () => {
    const s = staged(["t1", "t2", "t3"]);
    expect(focusStageIndex(s, 3).focusedId).toBe("t3");
    expect(focusStageIndex(s, 0)).toBe(s);
    expect(focusStageIndex(s, 9)).toBe(s);
    const empty = defaultTomteStageState();
    expect(focusStageIndex(empty, 1)).toBe(empty);
  });
});

describe("toggleZoomStageTomte", () => {
  it("zooms a tile and focuses it; zooming again clears", () => {
    const s = staged(["t1", "t2"]);
    const zoomed = toggleZoomStageTomte(s, "t2");
    expect(zoomed.zoomedId).toBe("t2");
    expect(zoomed.focusedId).toBe("t2");
    expect(toggleZoomStageTomte(zoomed, "t2").zoomedId).toBeNull();
  });
  it("ignores unknown tiles", () => {
    const s = staged(["t1"]);
    expect(toggleZoomStageTomte(s, "nope")).toBe(s);
  });
});

describe("setStageAutoFocus", () => {
  it("toggles and is a no-op when unchanged", () => {
    const s = defaultTomteStageState();
    expect(setStageAutoFocus(s, false)).toEqual({ ...s, autoFocus: false });
    expect(setStageAutoFocus(s, true)).toBe(s);
    expect(setStageAutoFocus({ ...s, autoFocus: false }, false)).toEqual({ ...s, autoFocus: false });
  });
});

describe("pruneMissingTomtes", () => {
  it("returns the same object when nothing is missing", () => {
    const s = staged(["t1", "t2"]);
    expect(pruneMissingTomtes(s, new Set(["t1", "t2", "t3"]))).toBe(s);
    const zoomed: TomteStageState = { ...s, zoomedId: "t1" };
    expect(pruneMissingTomtes(zoomed, new Set(["t1", "t2"]))).toBe(zoomed);
  });
  it("drops missing tiles and clears their focus/zoom", () => {
    const s: TomteStageState = { ...staged(["t1", "t2", "t3"]), zoomedId: "t2" };
    const r = pruneMissingTomtes(s, new Set(["t1", "t3"]));
    expect(r.stageIds).toEqual(["t1", "t3"]);
    expect(r.focusedId).toBe("t1");
    expect(r.zoomedId).toBeNull();
  });
  it("keeps a still-valid zoom", () => {
    const s: TomteStageState = { ...staged(["t1", "t2"]), zoomedId: "t2" };
    const r = pruneMissingTomtes(s, new Set(["t1", "t2"]));
    expect(r.zoomedId).toBe("t2");
    expect(r).toBe(s);
  });
  it("empties to a clean null-focus state", () => {
    const r = pruneMissingTomtes(staged(["t1", "t2"]), new Set(["t9"]));
    expect(r.stageIds).toEqual([]);
    expect(r.focusedId).toBeNull();
    expect(r.zoomedId).toBeNull();
  });
  it("collapses a 2→1 prune down to empty (no ghost 1-tile stage)", () => {
    const r = pruneMissingTomtes(staged(["t1", "t2"]), new Set(["t1"]));
    expect(r.stageIds).toEqual([]);
    expect(r.focusedId).toBeNull();
    expect(r.zoomedId).toBeNull();
  });
});

describe("normalizeTomteStageState", () => {
  it("rejects junk into the default state", () => {
    const base = defaultTomteStageState();
    expect(normalizeTomteStageState(null)).toEqual(base);
    expect(normalizeTomteStageState("nope")).toEqual(base);
    expect(normalizeTomteStageState(42)).toEqual(base);
    expect(normalizeTomteStageState({})).toEqual(base);
  });
  it("dedupes, trims, and caps stage IDs", () => {
    const r = normalizeTomteStageState({
      stageIds: [" t1 ", "t1", "", "t2", 42, "t3", "t4", "t5", "t6", "t7", "t8", "t9"],
      focusedId: "t2",
      zoomedId: "t9",
    });
    expect(r.stageIds).toEqual(["t1", "t2", "t3", "t4", "t5", "t6", "t7", "t8"]);
    expect(r.focusedId).toBe("t2");
    expect(r.zoomedId).toBeNull(); // t9 did not survive
  });
  it("falls back focus to the first staged tile when the stored one is gone", () => {
    const r = normalizeTomteStageState({ stageIds: ["t1", "t2"], focusedId: "ghost" });
    expect(r.focusedId).toBe("t1");
  });
  it("defaults autoFocus to true unless explicitly false", () => {
    expect(normalizeTomteStageState({ stageIds: [] }).autoFocus).toBe(true);
    expect(normalizeTomteStageState({ autoFocus: false }).autoFocus).toBe(false);
  });
  it("collapses a persisted 1-tile ghost stage to empty", () => {
    const r = normalizeTomteStageState({
      stageIds: ["t1"],
      focusedId: "t1",
      zoomedId: "t1",
      autoFocus: false,
    });
    expect(r).toEqual({
      stageIds: [],
      focusedId: null,
      zoomedId: null,
      autoFocus: false,
    });
  });
});

describe("formatStageCountLabel", () => {
  it("stays calm: plain counts below the near-cap threshold", () => {
    expect(formatStageCountLabel(0)).toBe("0 tiles");
    expect(formatStageCountLabel(1)).toBe("1 tile");
    expect(formatStageCountLabel(2)).toBe("2 tiles");
    expect(formatStageCountLabel(3)).toBe("3 tiles");
    expect(formatStageCountLabel(5)).toBe("5 tiles");
  });
  it("surfaces the cap only within the last two slots", () => {
    expect(formatStageCountLabel(6)).toBe("6 / 8 tiles");
    expect(formatStageCountLabel(7)).toBe("7 / 8 tiles");
    expect(formatStageCountLabel(8)).toBe("8 / 8 tiles");
  });
  it("handles a custom cap and degenerate counts", () => {
    expect(formatStageCountLabel(2, 4)).toBe("2 / 4 tiles");
    expect(formatStageCountLabel(3, 4)).toBe("3 / 4 tiles");
    expect(formatStageCountLabel(4, 4)).toBe("4 / 4 tiles");
    expect(formatStageCountLabel(-3)).toBe("0 tiles");
    expect(formatStageCountLabel(2.7)).toBe("2 tiles");
  });
});

describe("load/saveTomteStageState", () => {
  it("degrades to the default state without localStorage (pure-Node run)", () => {
    expect(loadTomteStageState()).toEqual(defaultTomteStageState());
    expect(() => saveTomteStageState(staged(["t1"]))).not.toThrow();
  });
});