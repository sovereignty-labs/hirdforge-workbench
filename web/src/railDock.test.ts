import { describe, expect, it } from "vitest";
import { loadRailDock, RAIL_DOCKS, RAIL_DOCK_KEY } from "./liveState";

// Pure-Node test: an in-memory Storage stand-in, no jsdom, no node:fs.
function memStorage(initial: Record<string, string>): {
  getItem(key: string): string | null;
} {
  return { getItem: (key) => initial[key] ?? null };
}

describe("loadRailDock", () => {
  it("defaults to left when nothing is persisted", () => {
    expect(loadRailDock(memStorage({}))).toBe("left");
  });

  it("honors a persisted right choice", () => {
    expect(loadRailDock(memStorage({ [RAIL_DOCK_KEY]: "right" }))).toBe(
      "right",
    );
  });

  it("honors a persisted left choice", () => {
    expect(loadRailDock(memStorage({ [RAIL_DOCK_KEY]: "left" }))).toBe("left");
  });

  it("migrates the retired top dock to left", () => {
    expect(loadRailDock(memStorage({ [RAIL_DOCK_KEY]: "top" }))).toBe("left");
  });

  it("migrates the retired bottom dock to left", () => {
    expect(
      loadRailDock(memStorage({ [RAIL_DOCK_KEY]: "bottom" })),
    ).toBe("left");
  });

  it("migrates garbage to left", () => {
    expect(loadRailDock(memStorage({ [RAIL_DOCK_KEY]: "sideways" }))).toBe(
      "left",
    );
  });

  it("survives a throwing storage (private mode)", () => {
    const throwing = {
      getItem(): string | null {
        throw new Error("private mode");
      },
    };
    expect(loadRailDock(throwing)).toBe("left");
  });
});

describe("RAIL_DOCKS", () => {
  it("offers only the left and right docks", () => {
    expect(RAIL_DOCKS).toEqual(["left", "right"]);
  });
});