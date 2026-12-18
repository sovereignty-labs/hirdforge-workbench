import { afterEach, describe, expect, it, vi } from "vitest";
import {
  buildModeHash,
  isTomteMutatingTool,
  MODE_STORAGE_KEY,
  WORKBENCH_MODES,
  loadSavedMode,
  modeForAltKey,
  parseModeHash,
  saveMode,
} from "./modes";
import { modesApi, serverMoodToTomteMood } from "./modesApi";

describe("WORKBENCH_MODES", () => {
  it("lists the four canonical modes in Alt+1..4 order", () => {
    expect(WORKBENCH_MODES.map((m) => [m.id, m.label, m.shortcut, m.digit])).toEqual([
      ["projects", "Projects", "Alt+1", "1"],
      ["chat", "Chat", "Alt+2", "2"],
      ["design", "Design", "Alt+3", "3"],
      ["tomte", "Tomtes", "Alt+4", "4"],
    ]);
  });
});

describe("parseModeHash", () => {
  it("handles empty and bare # hashes without forcing a mode", () => {
    const empty = {
      mode: null,
      settings: false,
      threadId: null,
      tomteId: null,
      artifactId: null,
    };
    expect(parseModeHash("")).toEqual(empty);
    expect(parseModeHash("#")).toEqual(empty);
    expect(parseModeHash("   ")).toEqual(empty);
  });

  it("preserves #settings routes without forcing a mode", () => {
    expect(parseModeHash("#settings")).toEqual({
      mode: null,
      settings: true,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#settings/harnesses?ok=1")).toEqual({
      mode: null,
      settings: true,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
  });

  it("preserves legacy #thread/<id> deep links as projects mode", () => {
    expect(parseModeHash("#thread/thr-123")).toEqual({
      mode: "projects",
      settings: false,
      threadId: "thr-123",
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#thread/thr%20abc?project=proj-1")).toEqual({
      mode: "projects",
      settings: false,
      threadId: "thr abc",
      tomteId: null,
      artifactId: null,
    });
  });

  it("parses #projects and #projects/thread/<id>", () => {
    expect(parseModeHash("#projects")).toEqual({
      mode: "projects",
      settings: false,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#projects/thread/t-99")).toEqual({
      mode: "projects",
      settings: false,
      threadId: "t-99",
      tomteId: null,
      artifactId: null,
    });
  });

  it("parses #chat and #chat/<id>", () => {
    expect(parseModeHash("#chat")).toEqual({
      mode: "chat",
      settings: false,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#chat/chat-42")).toEqual({
      mode: "chat",
      settings: false,
      threadId: "chat-42",
      tomteId: null,
      artifactId: null,
    });
  });

  it("parses #design, #design/thread/<id>, and optional /artifact/<aid>", () => {
    expect(parseModeHash("#design")).toEqual({
      mode: "design",
      settings: false,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#design/thread/d-1")).toEqual({
      mode: "design",
      settings: false,
      threadId: "d-1",
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#design/thread/d-1/artifact/art-7")).toEqual({
      mode: "design",
      settings: false,
      threadId: "d-1",
      tomteId: null,
      artifactId: "art-7",
    });
  });

  it("parses #tomte and #tomte/<id>", () => {
    expect(parseModeHash("#tomte")).toEqual({
      mode: "tomte",
      settings: false,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#tomte/nisse-1")).toEqual({
      mode: "tomte",
      settings: false,
      threadId: null,
      tomteId: "nisse-1",
      artifactId: null,
    });
  });

  it("parses #mode/<name> desktop deep links and rejects unknown modes", () => {
    expect(parseModeHash("#mode/projects")).toEqual({
      mode: "projects",
      settings: false,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#mode/chat")).toEqual({
      mode: "chat",
      settings: false,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#mode/design")).toEqual({
      mode: "design",
      settings: false,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#mode/tomte")).toEqual({
      mode: "tomte",
      settings: false,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
    expect(parseModeHash("#mode/design/thread/d-9/artifact/a-3")).toEqual({
      mode: "design",
      settings: false,
      threadId: "d-9",
      tomteId: null,
      artifactId: "a-3",
    });
    expect(parseModeHash("#mode/unknown")).toEqual({
      mode: null,
      settings: false,
      threadId: null,
      tomteId: null,
      artifactId: null,
    });
  });
});

describe("buildModeHash", () => {
  it("builds canonical hashes and keeps #thread/<id> for projects threads", () => {
    expect(buildModeHash("projects")).toBe("#projects");
    expect(buildModeHash("projects", { threadId: "thr-1" })).toBe("#thread/thr-1");
    expect(buildModeHash("chat")).toBe("#chat");
    expect(buildModeHash("chat", { threadId: "c-1" })).toBe("#chat/c-1");
    expect(buildModeHash("design")).toBe("#design");
    expect(buildModeHash("design", { threadId: "d-1" })).toBe("#design/thread/d-1");
    expect(buildModeHash("design", { threadId: "d-1", artifactId: "a-2" })).toBe(
      "#design/thread/d-1/artifact/a-2",
    );
    expect(buildModeHash("tomte")).toBe("#tomte");
    expect(buildModeHash("tomte", { tomteId: "tom-1" })).toBe("#tomte/tom-1");
  });

  it("round-trips through parseModeHash", () => {
    const cases = [
      buildModeHash("projects"),
      buildModeHash("projects", { threadId: "t-100" }),
      buildModeHash("chat"),
      buildModeHash("chat", { threadId: "c-200" }),
      buildModeHash("design"),
      buildModeHash("design", { threadId: "d-300" }),
      buildModeHash("design", { threadId: "d-300", artifactId: "art-9" }),
      buildModeHash("tomte"),
      buildModeHash("tomte", { tomteId: "tomte-abc" }),
    ];
    for (const h of cases) {
      const parsed = parseModeHash(h);
      expect(parsed.mode).not.toBeNull();
      expect(
        buildModeHash(parsed.mode!, {
          threadId: parsed.threadId,
          tomteId: parsed.tomteId,
          artifactId: parsed.artifactId,
        }),
      ).toBe(h);
    }
  });

  it("round-trips #mode/<name> deep links through buildModeHash and parseModeHash", () => {
    for (const m of WORKBENCH_MODES) {
      const parsed = parseModeHash(`#mode/${m.id}`);
      expect(parsed.mode).toBe(m.id);
      const canonical = buildModeHash(parsed.mode!);
      expect(parseModeHash(canonical).mode).toBe(m.id);
    }
  });
});

describe("modeForAltKey", () => {
  it("maps Alt+1..4 using key or Digit code", () => {
    expect(modeForAltKey({ altKey: true, key: "1" })).toBe("projects");
    expect(modeForAltKey({ altKey: true, key: "2" })).toBe("chat");
    expect(modeForAltKey({ altKey: true, key: "3" })).toBe("design");
    expect(modeForAltKey({ altKey: true, key: "4" })).toBe("tomte");

    expect(modeForAltKey({ altKey: true, key: "¡", code: "Digit1" })).toBe("projects");
    expect(modeForAltKey({ altKey: true, key: "™", code: "Digit2" })).toBe("chat");
    expect(modeForAltKey({ altKey: true, key: "£", code: "Digit3" })).toBe("design");
    expect(modeForAltKey({ altKey: true, key: "¢", code: "Digit4" })).toBe("tomte");
  });

  it("ignores non-Alt or modified ctrl/meta shortcuts and other keys", () => {
    expect(modeForAltKey({ altKey: false, key: "1", code: "Digit1" })).toBeNull();
    expect(modeForAltKey({ altKey: true, ctrlKey: true, key: "1" })).toBeNull();
    expect(modeForAltKey({ altKey: true, metaKey: true, key: "2" })).toBeNull();
    expect(modeForAltKey({ altKey: true, key: "5", code: "Digit5" })).toBeNull();
  });
});

describe("loadSavedMode / saveMode", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("defaults safely when localStorage is unavailable or throws", () => {
    expect(loadSavedMode()).toBe("projects");
    expect(() => saveMode("chat")).not.toThrow();

    vi.stubGlobal("localStorage", {
      getItem: () => {
        throw new Error("denied");
      },
      setItem: () => {
        throw new Error("denied");
      },
    });
    expect(loadSavedMode()).toBe("projects");
    expect(() => saveMode("design")).not.toThrow();
  });

  it("persists and reloads valid modes and rejects invalid stored values", () => {
    const store = new Map<string, string>();
    vi.stubGlobal("localStorage", {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => {
        store.set(k, v);
      },
    });

    expect(loadSavedMode()).toBe("projects");
    saveMode("tomte");
    expect(store.get(MODE_STORAGE_KEY)).toBe("tomte");
    expect(loadSavedMode()).toBe("tomte");

    store.set(MODE_STORAGE_KEY, "invalid-mode");
    expect(loadSavedMode()).toBe("projects");
  });
});

describe("serverMoodToTomteMood", () => {
  it("maps server needs_you to needs and preserves all other moods 1:1", () => {
    expect(serverMoodToTomteMood("needs_you")).toBe("needs");
    expect(serverMoodToTomteMood("asleep")).toBe("asleep");
    expect(serverMoodToTomteMood("working")).toBe("working");
    expect(serverMoodToTomteMood("done")).toBe("done");
    expect(serverMoodToTomteMood("unwell")).toBe("unwell");
  });
});

describe("modesApi defensive normalization", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("normalizes unexpected non-array JSON responses without crashing", async () => {
    vi.stubGlobal("window", {});
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => ({
        ok: true,
        status: 200,
        text: async () => "{}",
      })),
    );

    expect(await modesApi.listChats()).toEqual([]);
    expect(await modesApi.listTomtes()).toEqual([]);
    expect(await modesApi.listProjectArtifacts("p1")).toEqual([]);
  });
});

describe("isTomteMutatingTool", () => {
  it("matches the six lifecycle tools, bare or under an MCP prefix", () => {
    for (const verb of ["create", "update", "delete", "pause", "wake", "run"]) {
      expect(isTomteMutatingTool(`tomte_${verb}`)).toBe(true);
      expect(isTomteMutatingTool(`mcp__workbench__tomte_${verb}`)).toBe(true);
      expect(isTomteMutatingTool(`workbench.tomte_${verb}`)).toBe(true);
    }
  });
  it("ignores read-only and unrelated tools", () => {
    for (const name of ["tomte_list", "tomte_get", "notatomte_run", "tomte_run_now", "schedule_task", "", undefined, null, 5]) {
      expect(isTomteMutatingTool(name)).toBe(false);
    }
  });
});
