// Vitest unit tests for sticky focus: wb.lastTomteId / wb.lastProjectId /
// wb.lastThreadId persistence and the refreshTomtes reconciliation rules
// (a background refresh must NEVER randomly switch the active Tomte).
import { describe, expect, it } from "vitest";
import {
  LAST_PROJECT_ID_KEY,
  LAST_THREAD_ID_KEY,
  LAST_TOMTE_ID_KEY,
  loadLastProjectId,
  loadLastThreadId,
  loadLastTomteId,
  reconcileSelectedTomte,
  restoreProjectThread,
  saveLastProjectId as _saveLastProjectId,
  saveLastThreadId,
  saveLastTomteId,
} from "./focusState";

function makeStorage(initial: Record<string, string> = {}) {
  const store: Record<string, string> = { ...initial };
  return {
    getItem: (k: string) => store[k] ?? null,
    setItem: (k: string, v: string) => {
      store[k] = v;
    },
    removeItem: (k: string) => {
      delete store[k];
    },
    _store: store,
  };
}

describe("sticky focus localStorage keys", () => {
  it("uses wb.lastTomteId / wb.lastProjectId / wb.lastThreadId", () => {
    expect(LAST_TOMTE_ID_KEY).toBe("wb.lastTomteId");
    expect(LAST_PROJECT_ID_KEY).toBe("wb.lastProjectId");
    expect(LAST_THREAD_ID_KEY).toBe("wb.lastThreadId");
  });

  it("round-trips the Tomte id and clears with null", () => {
    const s = makeStorage();
    expect(loadLastTomteId(s)).toBeNull();
    saveLastTomteId(s, "tomte_9");
    expect(loadLastTomteId(s)).toBe("tomte_9");
    expect(s._store["wb.lastTomteId"]).toBe("tomte_9");
    saveLastTomteId(s, null);
    expect(loadLastTomteId(s)).toBeNull();
    expect("wb.lastTomteId" in s._store).toBe(false);
  });

  it("round-trips the project + thread ids independently", () => {
    const s = makeStorage({
      [LAST_PROJECT_ID_KEY]: "p_1_abc",
      [LAST_THREAD_ID_KEY]: "th_1_def",
    });
    expect(loadLastProjectId(s)).toBe("p_1_abc");
    expect(loadLastThreadId(s)).toBe("th_1_def");
    saveLastThreadId(s, null);
    expect(loadLastThreadId(s)).toBeNull();
    expect(loadLastProjectId(s)).toBe("p_1_abc");
  });

  it("treats blank and garbage values as unset", () => {
    const s = makeStorage({ [LAST_TOMTE_ID_KEY]: "   " });
    expect(loadLastTomteId(s)).toBeNull();
  });

  it("degrades to null when storage throws (private mode)", () => {
    const hostile = {
      getItem: () => {
        throw new Error("denied");
      },
    };
    expect(loadLastTomteId(hostile)).toBeNull();
    expect(loadLastProjectId(hostile)).toBeNull();
    expect(loadLastThreadId(hostile)).toBeNull();
    // Writes never throw either.
    expect(() => saveLastTomteId(hostile, "x")).not.toThrow();
  });
});

describe("restoreProjectThread", () => {
  const lists = {
    p1: [
      { id: "th_a", kind: "project" as const },
      { id: "th_chat", kind: "chat" as const },
      { id: "th_tomte", kind: "tomte" as const },
    ],
    p2: [{ id: "th_b", kind: undefined }],
  };

  it("restores a valid project/thread pair", () => {
    expect(restoreProjectThread("p1", "th_a", ["p1", "p2"], lists)).toEqual({
      projectId: "p1",
      threadId: "th_a",
    });
  });

  it("restores a thread with no kind (legacy rows)", () => {
    expect(restoreProjectThread("p2", "th_b", ["p1", "p2"], lists)).toEqual({
      projectId: "p2",
      threadId: "th_b",
    });
  });

  it("never restores a tomte thread into Projects", () => {
    expect(restoreProjectThread("p1", "th_tomte", ["p1"], lists)).toEqual({
      projectId: null,
      threadId: null,
    });
  });

  it("never restores a chat thread into Projects", () => {
    expect(restoreProjectThread("p1", "th_chat", ["p1"], lists)).toEqual({
      projectId: null,
      threadId: null,
    });
  });

  it("refuses a thread that does not exist", () => {
    expect(restoreProjectThread("p1", "th_gone", ["p1"], lists)).toEqual({
      projectId: null,
      threadId: null,
    });
  });

  it("refuses a project that no longer exists", () => {
    expect(restoreProjectThread("p_gone", "th_a", ["p1"], lists)).toEqual({
      projectId: null,
      threadId: null,
    });
  });

  it("refuses a thread saved under the wrong project", () => {
    expect(restoreProjectThread("p2", "th_a", ["p1", "p2"], lists)).toEqual({
      projectId: null,
      threadId: null,
    });
  });

  it("refuses unset or empty saved values", () => {
    expect(restoreProjectThread(null, "th_a", ["p1"], lists)).toEqual({
      projectId: null,
      threadId: null,
    });
    expect(restoreProjectThread("p1", null, ["p1"], lists)).toEqual({
      projectId: null,
      threadId: null,
    });
  });
});

describe("reconcileSelectedTomte (refreshTomtes focus rules)", () => {
  const list = [{ id: "t_nisse" }, { id: "t_odin" }, { id: "t_chuck" }];

  it("keeps the current selection when it is still in the list", () => {
    expect(
      reconcileSelectedTomte({ current: "t_odin", list, lastSaved: "t_nisse" }),
    ).toBe("t_odin");
  });

  it("never switches away from a valid current selection even when the list reorders", () => {
    const reordered = [{ id: "t_chuck" }, { id: "t_odin" }, { id: "t_nisse" }];
    expect(
      reconcileSelectedTomte({
        current: "t_odin",
        list: reordered,
        lastSaved: "t_chuck",
      }),
    ).toBe("t_odin");
  });

  it("falls back to the saved wb.lastTomteId when current is gone", () => {
    expect(
      reconcileSelectedTomte({
        current: "t_deleted",
        list,
        lastSaved: "t_chuck",
      }),
    ).toBe("t_chuck");
  });

  it("falls back to list[0] only when neither current nor saved exists", () => {
    expect(
      reconcileSelectedTomte({
        current: "t_deleted",
        list,
        lastSaved: "t_also_gone",
      }),
    ).toBe("t_nisse");
    expect(
      reconcileSelectedTomte({ current: null, list, lastSaved: null }),
    ).toBe("t_nisse");
  });

  it("returns null for an empty list with nothing saved", () => {
    expect(
      reconcileSelectedTomte({ current: "t_x", list: [], lastSaved: null }),
    ).toBeNull();
  });

  it("a sticky session: current stays pinned across many background refreshes", () => {
    let sel: string | null = "t_chuck";
    for (let i = 0; i < 5; i++) {
      const shuffled =
        i % 2 === 0
          ? [{ id: "t_odin" }, { id: "t_chuck" }, { id: "t_nisse" }]
          : [{ id: "t_nisse" }, { id: "t_odin" }, { id: "t_chuck" }];
      sel = reconcileSelectedTomte({
        current: sel,
        list: shuffled,
        lastSaved: "t_odin",
      });
    }
    expect(sel).toBe("t_chuck");
  });
});
