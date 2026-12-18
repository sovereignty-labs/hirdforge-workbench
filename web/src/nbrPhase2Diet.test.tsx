import { lazy, Suspense } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import appSource from "./App.tsx?raw";
import chatWorkspaceSource from "./ChatWorkspace.tsx?raw";
import designStudioSource from "./DesignStudio.tsx?raw";
import stylesCss from "./styles.css?raw";
import tomteWorkspaceSource from "./TomteWorkspace.tsx?raw";
import { computeActiveThreadStreamIds, shouldPollTomtes } from "./events";
import { loadRightRailOpen, saveRightRailOpen, shouldHandleDrawerHotkey } from "./liveState";

function makeBaseStreamInput() {
  return {
    mode: "projects" as const,
    isTiledMode: false,
    selectedThread: null as string | null,
    selectedChatId: "c_idle_1",
    selectedTomteId: "tm_idle_1",
    autotileTileIds: ["t_tile_a", "t_tile_b"],
    tomteStageIds: ["tm_idle_1", "tm_idle_2"],
    threadsByProject: {
      p_1: [
        { id: "t_1" },
        { id: "t_2" },
        { id: "t_6" },
        { id: "t_7" },
        { id: "t_8" },
        { id: "t_9" },
        { id: "t_10" },
      ],
    },
    chats: [{ id: "c_idle_1", session: null }],
    tomtes: [
      { id: "tm_idle_1", thread_id: "t_tm_1", mood: "asleep", pending_holds: 0, pending_questions: 0 },
      { id: "tm_idle_2", thread_id: "t_tm_2", mood: "asleep", pending_holds: 0, pending_questions: 0 },
    ],
    isLiveThread: () => false,
    isLiveSession: (s: { status?: string } | null | undefined) =>
      Boolean(s && s.status !== "finished" && s.status !== "error" && s.status !== "cancelled"),
    isActiveSubagent: (st: string) => st === "running" || st === "queued" || st === "held",
  };
}

describe("NBR Phase 2 — Idle-WS & Polling Diet", () => {
  it("opens zero idle per-thread WebSockets for background sidebar threads on Projects boot", () => {
    const ids = computeActiveThreadStreamIds(makeBaseStreamInput());
    expect(ids).toEqual([]);
  });

  it("opens per-thread WS only for selected/tiled/live threads, never idle siblings", () => {
    const base = makeBaseStreamInput();
    const withSelected = computeActiveThreadStreamIds({
      ...base,
      selectedThread: "t_1",
    });
    expect(withSelected).toEqual(["t_1"]);

    const withTiledAndLive = computeActiveThreadStreamIds({
      ...base,
      isTiledMode: true,
      selectedThread: "t_tile_a",
      threadsByProject: {
        p_1: [
          { id: "t_tile_a" },
          { id: "t_tile_b" },
          { id: "t_6" },
          { id: "t_7", pending_decision_count: 1 },
          { id: "t_8", subagent_status: "running" },
          { id: "t_9" },
          { id: "t_10" },
        ],
      },
    });
    expect(withTiledAndLive).toEqual(["t_7", "t_8", "t_tile_a", "t_tile_b"]);
    expect(withTiledAndLive).not.toContain("t_6");
    expect(withTiledAndLive).not.toContain("t_9");
    expect(withTiledAndLive).not.toContain("t_10");
  });

  it("scopes chat and tomte stage streams to their own modes unless live", () => {
    const base = makeBaseStreamInput();
    expect(
      computeActiveThreadStreamIds({
        ...base,
        mode: "chat",
      }),
    ).toEqual(["c_idle_1"]);

    expect(
      computeActiveThreadStreamIds({
        ...base,
        mode: "tomte",
      }),
    ).toEqual(["t_tm_1", "t_tm_2"]);

    // A working Tomte stays streamed in Projects mode, idle Tomtes do not.
    expect(
      computeActiveThreadStreamIds({
        ...base,
        mode: "projects",
        tomtes: [
          { id: "tm_idle_1", thread_id: "t_tm_1", mood: "asleep", pending_holds: 0, pending_questions: 0 },
          { id: "tm_busy_2", thread_id: "t_tm_2", mood: "working", pending_holds: 0, pending_questions: 0 },
        ],
      }),
    ).toEqual(["t_tm_2"]);
  });

  it("stops the 15s refreshTomtes poller on Projects/Chat when WS is connected", () => {
    expect(shouldPollTomtes(false, "projects", true)).toBe(false);
    expect(shouldPollTomtes(false, "chat", true)).toBe(false);
    expect(shouldPollTomtes(false, "design", true)).toBe(false);
    expect(shouldPollTomtes(false, "tomte", true)).toBe(true);
    expect(shouldPollTomtes(false, "projects", false)).toBe(true);
    expect(shouldPollTomtes(false, "chat", false)).toBe(true);
    expect(shouldPollTomtes(true, "tomte", false)).toBe(false);
  });
});

describe("NBR Phase 2 — React.lazy Code-Splitting & Suspense Fallbacks", () => {
  it("renders the lightweight loading-pane Suspense fallback before a lazy chunk resolves", () => {
    const PendingPane = lazy(() => new Promise<{ default: () => null }>(() => {}));
    const html = renderToStaticMarkup(
      <Suspense fallback={<div className="loading-pane">Loading…</div>}>
        <PendingPane />
      </Suspense>,
    );
    expect(html).toContain('class="loading-pane"');
    expect(html).toContain("Loading…");
  });

  it("lazily imports all heavy non-initial views and defers mode-specific CSS out of App.tsx", () => {
    const lazyTargets = [
      "./SettingsView",
      "./DesignStudio",
      "./TomteWorkspace",
      "./ChatWorkspace",
      "./GitPanel",
      "./components/FirstRunWizard",
      "./RightRailDrawer",
      "./AutotileGrid",
    ];
    for (const target of lazyTargets) {
      expect(appSource).toMatch(
        new RegExp(`lazy\\(\\s*\\(\\)\\s*=>\\s*import\\(["']${target.replace(".", "\\.")}["']\\)`),
      );
    }

    // PhonePairingCard + qrcode only load dynamically if pathname === "/pair".
    expect(appSource).not.toMatch(/import\s+\{[^}]*PhonePairingCard/);
    expect(appSource).toContain('window.location.pathname !== "/pair"');
    expect(appSource).toContain('import("./components/PhonePairingCard")');

    // Mode-specific CSS stays inside the lazy workspace chunks, not initial App.tsx.
    expect(appSource).not.toContain('import "./chat.css"');
    expect(appSource).not.toContain('import "./design.css"');
    expect(appSource).not.toContain('import "./tomteWorkspace.css"');
    expect(chatWorkspaceSource).toContain('import "./chat.css"');
    expect(designStudioSource).toContain('import "./design.css"');
    expect(tomteWorkspaceSource).toContain('import "./tomteWorkspace.css"');

    // Collapsed right rail renders the edge pull-tab directly without mounting RightRailDrawer.
    expect(appSource).toContain("rightRailOpen ? (");
    expect(appSource).toContain("data-right-rail-toggle");
    expect(stylesCss).toContain(".loading-pane");
    expect(stylesCss).toContain(".rr-edge-tab");
  });

  it("defers chats on Projects boot, caches harnesses per session, and handles tomte.* WS frames", () => {
    const bootEffectMatch = appSource.match(
      /useEffect\(\(\)\s*=>\s*\{\s*void refreshAll\(\);[\s\S]{0,160}?\},\s*\[refreshAll,\s*refreshTomtes\]\)/,
    );
    expect(bootEffectMatch).not.toBeNull();
    expect(bootEffectMatch![0]).not.toContain("refreshChats");

    expect(appSource).toContain("harnessesLoadedRef");
    expect(appSource).toContain('env.kind.startsWith("tomte.")');
    expect(appSource).toContain("isVisibleQueueThread");
  });

  it("keeps right-rail open persistence and hotkey helpers functional in liveState.ts", () => {
    const store = new Map<string, string>();
    const storage = {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => {
        store.set(k, v);
      },
    };
    expect(loadRightRailOpen(storage)).toBe(false);
    saveRightRailOpen(storage, true);
    expect(loadRightRailOpen(storage)).toBe(true);
    expect(shouldHandleDrawerHotkey({ key: "]" })).toBe(true);
    expect(shouldHandleDrawerHotkey({ key: "]", target: { tagName: "TEXTAREA" } })).toBe(false);
  });
});
