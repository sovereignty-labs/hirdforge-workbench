// Unit tests for RightRailDrawer, Left Sidebar project grouping, 4 bounded
// companion widgets, CSS conformance, and top-bar cleanliness (Track U2).

import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import appTopBarSource from "./AppTopBar.tsx?raw";
import {
  ALL_PROJECTS_COLLAPSED_KEY,
  categorizeProjects,
  isAllProjectsGroupCollapsed,
  loadAllProjectsCollapsed,
  loadPinnedProjects,
  PINNED_PROJECTS_KEY,
  saveAllProjectsCollapsed,
  savePinnedProjects,
} from "./App";
import type { Project, ScheduledTask, Thread, ThreadPullsResponse } from "./api";
import type { ThreadLiveStatus } from "./liveStore";
import type { TomteRecord } from "./modesApi";
import {
  buildNextUpItems,
  classifyCiState,
  collectLiveRadarItems,
  collectOpenPulls,
  formatCountdown,
  NEXT_UP_MAX_RUNS,
  RADAR_MAX_ROWS,
} from "./RailBuiltinWidgets";
import rightRailCss from "./rightRail.css?raw";
import {
  DEFAULT_BUILTIN_WIDGETS,
  loadBuiltinWidgetConfig,
  loadPinnedCustomWidgets,
  loadRightRailOpen,
  moveBuiltinWidget,
  moveCustomWidget,
  RIGHT_RAIL_CONFIG_KEY,
  RIGHT_RAIL_OPEN_KEY,
  RIGHT_RAIL_ORDER_KEY,
  RIGHT_RAIL_PINNED_KEY,
  loadUnifiedWidgetOrder,
  mergeWidgetOrder,
  saveUnifiedWidgetOrder,
  reorderWidgetIds,
  RightRailDrawer,
  saveBuiltinWidgetConfig,
  savePinnedCustomWidgets,
  saveRightRailOpen,
  setBuiltinWidgetPinned,
  shouldHandleDrawerHotkey,
  sortWidgetEntries,
  toggleBuiltinWidget,
} from "./RightRailDrawer";
import type { RailWidget } from "./widgetsApi";

function makeMemStorage(initial: Record<string, string> = {}) {
  const store = { ...initial };
  return {
    getItem: (key: string) => (key in store ? store[key]! : null),
    setItem: (key: string, value: string) => {
      store[key] = value;
    },
    dump: () => store,
  };
}

describe("RightRailDrawer persistence & widget config", () => {
  it("persists open/closed state in localStorage and defaults closed", () => {
    const st = makeMemStorage();
    expect(loadRightRailOpen(st)).toBe(false);
    saveRightRailOpen(st, true);
    expect(st.dump()[RIGHT_RAIL_OPEN_KEY]).toBe("true");
    expect(loadRightRailOpen(st)).toBe(true);
    saveRightRailOpen(st, false);
    expect(loadRightRailOpen(st)).toBe(false);

    expect(
      loadRightRailOpen({
        getItem() {
          throw new Error("storage blocked");
        },
      }),
    ).toBe(false);
  });

  it("toggles and reorders built-in and custom widgets cleanly", () => {
    const cfg = loadBuiltinWidgetConfig(makeMemStorage());
    expect(cfg).toHaveLength(DEFAULT_BUILTIN_WIDGETS.length);

    const toggled = toggleBuiltinWidget(cfg, "radar");
    expect(toggled.find((w) => w.id === "radar")?.enabled).toBe(false);

    const moved = moveBuiltinWidget(toggled, "radar", "up");
    expect(moved[0]!.id).toBe("radar");
    expect(moved[1]!.id).toBe("lanes");

    const custom: RailWidget[] = [
      {
        id: "w1",
        name: "One",
        description: "",
        enabled: true,
        position: 0,
        height_px: 150,
        subscriptions: [],
        html: "<div>1</div>",
      },
      {
        id: "w2",
        name: "Two",
        description: "",
        enabled: true,
        position: 1,
        height_px: 150,
        subscriptions: [],
        html: "<div>2</div>",
      },
    ];
    const reordered = moveCustomWidget(custom, "w2", "up");
    expect(reordered.map((w) => w.id)).toEqual(["w2", "w1"]);
    expect(reordered.map((w) => w.position)).toEqual([0, 1]);
  });

  it("pins & persists builtin widgets and sorts pinned-first", () => {
    const st = makeMemStorage();
    const cfg = loadBuiltinWidgetConfig(st);

    const pinned = setBuiltinWidgetPinned(cfg, "radar", true);
    expect(pinned.find((w) => w.id === "radar")?.pinned).toBe(true);
    expect(pinned.find((w) => w.id === "lanes")?.pinned ?? false).toBe(false);

    saveBuiltinWidgetConfig(st, pinned);
    const round = loadBuiltinWidgetConfig(st);
    expect(round.find((w) => w.id === "radar")?.pinned).toBe(true);
    expect(JSON.parse(st.dump()[RIGHT_RAIL_CONFIG_KEY]!).find(
      (e: { id: string }) => e.id === "radar",
    )!.pinned).toBe(true);

    // Pinned entries rise to the top, preserving configured order otherwise.
    const sorted = sortWidgetEntries(pinned);
    expect(sorted[0]!.id).toBe("radar");
    expect(sorted[sorted.length - 1]!.id).not.toBe("radar");
    // Sort is stable & idempotent for the remaining order.
    expect(sortWidgetEntries(sorted).map((w) => w.id)).toEqual(
      sorted.map((w) => w.id),
    );

    // Unpinning removes the pin and the widget sinks back into the pool.
    const unpinned = setBuiltinWidgetPinned(pinned, "radar", false);
    expect(unpinned.find((w) => w.id === "radar")?.pinned).toBe(false);
    saveBuiltinWidgetConfig(st, unpinned);
    expect(loadBuiltinWidgetConfig(st).find((w) => w.id === "radar")?.pinned ?? false).toBe(false);
  });

  it("persists custom-widget pin state in wb.rightRailPinnedCustom", () => {
    const st = makeMemStorage();
    expect(loadPinnedCustomWidgets(st).size).toBe(0); // defaults to empty set

    savePinnedCustomWidgets(st, new Set(["w1", "w2"]));
    expect(JSON.parse(st.dump()[RIGHT_RAIL_PINNED_KEY]!)).toEqual(["w1", "w2"]);
    const loaded = loadPinnedCustomWidgets(st);
    expect(loaded.has("w1")).toBe(true);
    expect(loaded.has("w3")).toBe(false);

    // Corrupt storage degrades to an empty set instead of throwing.
    st.setItem(RIGHT_RAIL_PINNED_KEY, "{not json");
    expect(loadPinnedCustomWidgets(st).size).toBe(0);
    st.setItem(RIGHT_RAIL_PINNED_KEY, "not-an-array");
    expect(loadPinnedCustomWidgets(st).size).toBe(0);
  });

  it("drag-reorders unpinned widgets and refuses self/pinned drags", () => {
    // Contract: the dragged id is inserted immediately BEFORE the target id,
    // so an adjacent down-drag is already in place (no-op).
    const ids = ["w1", "w2", "w3"];
    expect(reorderWidgetIds(ids, "w2", "w3")).toEqual(ids);
    expect(reorderWidgetIds(ids, "w3", "w1")).toEqual(["w3", "w1", "w2"]);
    expect(reorderWidgetIds(ids, "w1", "w3")).toEqual(["w2", "w1", "w3"]);
    // Self-drag and unknown ids are no-ops that never mutate the input.
    expect(reorderWidgetIds(ids, "w2", "w2")).toEqual(ids);
    expect(reorderWidgetIds(ids, "nope", "w1")).toEqual(ids);
    expect(reorderWidgetIds(ids, "w1", "nope")).toEqual(ids);
    expect(ids).toEqual(["w1", "w2", "w3"]);

    // Pinned widgets are locked against dragging: with them filtered out of
    // the draggable pool, they can never appear as drag or drop targets.
    const entries = [
      { id: "w1", pinned: false },
      { id: "w2", pinned: true },
      { id: "w3", pinned: false },
    ];
    const draggable = entries.filter((e) => !e.pinned).map((e) => e.id);
    expect(draggable).toEqual(["w1", "w3"]);
    expect(reorderWidgetIds(draggable, "w1", "w2")).toEqual(["w1", "w3"]); // w2 pinned: not a valid target
    expect(reorderWidgetIds(draggable, "w2", "w1")).toEqual(["w1", "w3"]); // w2 pinned: not a valid drag source
    expect(reorderWidgetIds(draggable, "w1", "w3")).toEqual(["w1", "w3"]); // already adjacent

    // End-to-end: pinned widgets stay locked at the top because the unified
    // order is filtered to unpinned ids before drag-reordering.
    const unpinned = ["w4", "w2", "w3"];
    const moved = reorderWidgetIds(unpinned, "w3", "w2");
    expect(moved).toEqual(["w4", "w3", "w2"]);
    expect(moved[0]).toBe("w4"); // pinned widget w1 never enters the pool
  });

  it("guards the `]` hotkey against inputs and modifier keys", () => {
    expect(shouldHandleDrawerHotkey({ key: "]" })).toBe(true);
    expect(shouldHandleDrawerHotkey({ key: "[", })).toBe(false);
    expect(shouldHandleDrawerHotkey({ key: "]", metaKey: true })).toBe(false);
    expect(shouldHandleDrawerHotkey({ key: "]", ctrlKey: true })).toBe(false);
    expect(
      shouldHandleDrawerHotkey({ key: "]", target: { tagName: "INPUT" } }),
    ).toBe(false);
    expect(
      shouldHandleDrawerHotkey({ key: "]", target: { tagName: "TEXTAREA" } }),
    ).toBe(false);
    expect(
      shouldHandleDrawerHotkey({
        key: "]",
        target: { tagName: "DIV", isContentEditable: true },
      }),
    ).toBe(false);
  });
});

describe("Unified Custom Bar widget ordering (built-ins + custom)", () => {
  it("reorderWidgetIds supports placement 'after' (drag to bottom works)", () => {
    const ids = ["lanes", "radar", "prs"];
    // Default placement stays "before" (backwards compatible).
    expect(reorderWidgetIds(ids, "lanes", "prs")).toEqual(["radar", "lanes", "prs"]);
    // Placement "after": dragging a top widget to the bottom places it last.
    expect(reorderWidgetIds(ids, "lanes", "prs", "after")).toEqual([
      "radar",
      "prs",
      "lanes",
    ]);
    expect(reorderWidgetIds(ids, "lanes", "radar", "after")).toEqual([
      "radar",
      "lanes",
      "prs",
    ]);
    // Dragging the last widget "after" the last widget is a no-op.
    expect(reorderWidgetIds(ids, "prs", "prs", "after")).toEqual(ids);
    // Self-drag and unknown ids stay no-ops.
    expect(reorderWidgetIds(ids, "lanes", "lanes", "after")).toEqual(ids);
    expect(reorderWidgetIds(ids, "nope", "lanes", "after")).toEqual(ids);
    expect(reorderWidgetIds(ids, "lanes", "nope", "after")).toEqual(ids);
  });

  it("unified order mixes built-ins and custom widgets freely", () => {
    const order = ["prs", "mywidget", "lanes", "other", "radar"];
    // Drag a built-in between two custom widgets.
    expect(reorderWidgetIds(order, "lanes", "other", "after")).toEqual([
      "prs",
      "mywidget",
      "other",
      "lanes",
      "radar",
    ]);
  });

  it("mergeWidgetOrder migrates stored order and appends new ids", () => {
    const defaults = ["lanes", "radar", "prs", "voice", "nextup", "w1", "w2"];
    // Stored order wins for ids that still exist.
    const stored = ["prs", "w2", "lanes"];
    expect(mergeWidgetOrder(stored, defaults)).toEqual([
      "prs",
      "w2",
      "lanes",
      "radar",
      "voice",
      "nextup",
      "w1",
    ]);
    // Duplicates collapse; kept order is stable.
    expect(mergeWidgetOrder(["prs", "prs", "lanes"], ["prs", "lanes"])).toEqual([
      "prs",
      "lanes",
    ]);
    // Stored order that no longer matches reality falls back to defaults via
    // mergeWidgetOrder at render time (see above).
  });

  it("loadUnifiedWidgetOrder persists across reload and migrates cleanly", () => {
    const st = makeMemStorage();
    // Missing storage falls back to defaults (builtins then custom by position).
    expect(loadUnifiedWidgetOrder(st, ["lanes", "w1"])).toEqual(["lanes", "w1"]);
    saveUnifiedWidgetOrder(st, ["w1", "lanes", "radar"]);
    // Reload reads the same order back.
    expect(loadUnifiedWidgetOrder(st, ["lanes", "radar", "prs", "w1"])).toEqual([
      "w1",
      "lanes",
      "radar",
    ]);
    // Corrupt storage degrades to defaults instead of throwing.
    st.setItem(RIGHT_RAIL_ORDER_KEY, "{not json");
    expect(loadUnifiedWidgetOrder(st, ["lanes"])).toEqual(["lanes"]);
    st.setItem(RIGHT_RAIL_ORDER_KEY, "[1,2,3]");
    // Non-string entries are filtered out (never crash the drawer).
    expect(loadUnifiedWidgetOrder(st, ["lanes"])).toEqual([]);
    expect(loadUnifiedWidgetOrder(st, ["lanes"])).toEqual([]);
  });

  it("CSS defines drop-before/drop-after indicator lines", () => {
    expect(rightRailCss).toContain(".rr-card.is-drop-before::before");
    expect(rightRailCss).toContain(".rr-card.is-drop-after::after");
  });
});

describe("4 bounded companion widgets logic", () => {
  it("Live Radar bounds rows to max 6 and prioritizes held/waiting over running", () => {
    const threads: Thread[] = Array.from({ length: 8 }, (_, i) => ({
      id: `t_${i}`,
      project_id: "p_1",
      title: `Thread ${i}`,
      branch: "main",
      base_branch: "main",
      worktree_path: "/tmp/wt",
      session: {
        id: `s_${i}`,
        status: "running",
        started_at: "2026-12-10T10:00:00Z",
        model: "qwen",
      },
      created_at: "2026-12-10T10:00:00Z",
    }));
    const live: Record<string, ThreadLiveStatus> = {};
    for (const t of threads) {
      live[t.id] = {
        session: t.session,
        held: t.id === "t_7",
        heldRecords: [],
        reconnected: false,
        hasRun: true,
        stoppedSessionId: null,
      };
    }

    const res = collectLiveRadarItems({
      threads: { p_1: threads },
      live,
      tomtes: [],
    });
    expect(res.totalCount).toBe(8);
    expect(res.visible).toHaveLength(RADAR_MAX_ROWS);
    expect(res.overflowCount).toBe(2);
    expect(res.visible[0]!.id).toBe("t_7");
    expect(res.visible[0]!.status).toBe("held");
  });

  it("Open PRs & CI classifies green/amber/red CI states and rejects unsafe URLs", () => {
    expect(classifyCiState("success").tone).toBe("green");
    expect(classifyCiState("failure").tone).toBe("red");
    expect(classifyCiState("pending").tone).toBe("amber");

    const pulls: Record<string, ThreadPullsResponse> = {
      t_1: {
        attention_state: "watching",
        watched_pr_count: 2,
        pulls: [
          {
            id: "pr_1",
            thread_id: "t_1",
            repo_url: "https://git.example/o/r",
            number: 42,
            web_url: "https://git.example/o/r/pulls/42",
            title: "Telemetry drawer",
            head_ref: "feat/ui",
            base_ref: "main",
            watch_state: "watching",
            pr_state: "open",
            merged: false,
            head_sha: "abc",
            ci_state: "success",
            comment_count: 0,
            escalated: false,
            updated_at: "2026-12-10T10:00:00Z",
          },
          {
            id: "pr_bad",
            thread_id: "t_1",
            repo_url: "https://git.example/o/r",
            number: 43,
            web_url: "javascript:alert(1)",
            title: "Bad link",
            head_ref: "feat/bad",
            base_ref: "main",
            watch_state: "watching",
            pr_state: "open",
            merged: false,
            head_sha: "def",
            ci_state: "failure",
            comment_count: 0,
            escalated: false,
            updated_at: "2026-12-10T10:05:00Z",
          },
        ],
      },
    };
    const out = collectOpenPulls(pulls);
    expect(out.totalCount).toBe(2);
    expect(out.visible[0]!.ci.tone).toBe("red");
    expect(out.visible[0]!.safeUrl).toBeNull();
    expect(out.visible[1]!.ci.tone).toBe("green");
    expect(out.visible[1]!.safeUrl).toBe("https://git.example/o/r/pulls/42");
  });

  it("Next Up caps scheduled/Tomte runs at max 3 and formats countdowns", () => {
    const now = Date.parse("2026-12-10T12:00:00Z");
    expect(formatCountdown("2026-12-10T12:04:00Z", now)).toBe("in 4m");
    expect(formatCountdown("2026-12-10T11:59:00Z", now)).toBe("due now");

    const tasks: ScheduledTask[] = [1, 2, 3, 4].map((n) => ({
      id: `sched_${n}`,
      scheduled_task_id: `sched_${n}`,
      project_id: "p_1",
      title: `Run ${n}`,
      prompt: "check",
      schedule_type: "interval",
      schedule: { type: "interval", everyMs: 60000 },
      enabled: true,
      bind_to_current_thread: false,
      access_mode: "read",
      harness_id: "native",
      signature_configured: false,
      next_run_at: new Date(now + n * 60_000).toISOString(),
      run_count: 0,
      created_at: "",
      updated_at: "",
    }));

    const tomtes: TomteRecord[] = [
      {
        id: "tm_1",
        name: "Tinker",
        role: "CI watcher",
        soul_md: "",
        project_ids: ["p_1"],
        harness: "native",
        model: "qwen",
        autonomy_level: "chores",
        loop_preset: "verify",
        thread_id: "t_tm_1",
        paused: false,
        mood: "working",
        evidence_chip: "",
        pending_holds: 0,
        pending_questions: 0,
        active_loop: {
          id: "loop_1",
          status: "running",
          iteration: 2,
          max_iterations: 5,
          preset: "verify-until-green",
        },
        created_at: "",
        updated_at: "",
      },
    ];

    const res = buildNextUpItems({
      scheduledTasks: { p_1: tasks },
      tomtes,
      nowMs: now,
    });
    expect(res.loops).toHaveLength(1);
    expect(res.upcoming).toHaveLength(NEXT_UP_MAX_RUNS);
    expect(res.upcoming.map((u) => u.id)).toEqual([
      "sched_1",
      "sched_2",
      "sched_3",
    ]);
  });
});

describe("Left Sidebar project grouping & filter", () => {
  it("groups projects into Pinned -> Active -> All Projects and persists pins", () => {
    const st = makeMemStorage();
    const pins = new Set(["p_pin"]);
    savePinnedProjects(st, pins);
    expect(JSON.parse(st.dump()[PINNED_PROJECTS_KEY]!)).toEqual(["p_pin"]);
    expect(loadPinnedProjects(st).has("p_pin")).toBe(true);

    const makeProj = (id: string, name: string): Project => ({
      id,
      name,
      path: `/work/${name}`,
      is_git_repo: true,
      default_model: "qwen",
      created_at: "",
      sort_key: 0,
    });

    const projects = [
      makeProj("p_quiet", "quiet-repo"),
      makeProj("p_active", "active-repo"),
      makeProj("p_pin", "pinned-repo"),
    ];
    const threads: Record<string, Thread[]> = {
      p_active: [
        {
          id: "t_act",
          project_id: "p_active",
          title: "live",
          branch: "main",
          base_branch: "main",
          worktree_path: "",
          session: { id: "s_1", status: "running", started_at: "", model: "qwen" },
          created_at: "",
        },
      ],
    };
    const live: Record<string, ThreadLiveStatus> = {
      t_act: {
        session: threads.p_active![0]!.session,
        held: false,
        heldRecords: [],
        reconnected: false,
        hasRun: true,
        stoppedSessionId: null,
      },
    };

    const grouped = categorizeProjects(projects, threads, live, pins, "");
    expect(grouped.pinned.map((p) => p.id)).toEqual(["p_pin"]);
    expect(grouped.active.map((p) => p.id)).toEqual(["p_active"]);
    expect(grouped.all.map((p) => p.id)).toEqual(["p_quiet"]);

    const filtered = categorizeProjects(projects, threads, live, pins, "active");
    expect(filtered.pinned).toHaveLength(0);
    expect(filtered.active.map((p) => p.id)).toEqual(["p_active"]);
    expect(filtered.all).toHaveLength(0);
  });

  it("treats projects with non-archived thread activity in the last 24h as Active", () => {
    const nowMs = Date.parse("2026-12-10T12:00:00Z");
    const makeProj = (id: string, name: string): Project => ({
      id,
      name,
      path: `/work/${name}`,
      is_git_repo: true,
      default_model: "qwen",
      created_at: "",
      sort_key: 0,
    });
    const makeThread = (
      id: string,
      projectId: string,
      overrides: Partial<Thread> = {},
    ): Thread => ({
      id,
      project_id: projectId,
      title: id,
      branch: "main",
      base_branch: "main",
      worktree_path: "",
      session: null,
      created_at: "2026-12-01T00:00:00Z",
      ...overrides,
    });

    const projects = [
      makeProj("p_recent_created", "recent-created"),
      makeProj("p_recent_session", "recent-session"),
      makeProj("p_recent_finished", "recent-finished"),
      makeProj("p_old_active", "old-active"),
      makeProj("p_stale", "stale-repo"),
      makeProj("p_archived_only", "archived-only"),
    ];
    const threads: Record<string, Thread[]> = {
      p_recent_created: [
        makeThread("t_1", "p_recent_created", {
          created_at: "2026-12-10T06:00:00Z", // 6h ago -> Active
        }),
      ],
      p_recent_session: [
        makeThread("t_2", "p_recent_session", {
          created_at: "2026-12-01T00:00:00Z",
          session: {
            id: "s_old_done",
            status: "finished",
            started_at: "2026-12-09T13:00:00Z", // 23h ago -> Active
            model: "qwen",
          },
        }),
      ],
      p_recent_finished: [
        makeThread("t_3", "p_recent_finished", {
          created_at: "2026-12-01T00:00:00Z",
          last_session_finished_at: "2026-12-10T11:30:00Z", // 30m ago -> Active
        }),
      ],
      // Wave 3.7 QA (Track Q3 fix 4): thread created 5 days ago but still
      // receiving messages (updated_at 10m ago) must stay in Active —
      // the old code keyed off created_at and dropped it out.
      p_old_active: [
        makeThread("t_old", "p_old_active", {
          created_at: "2026-12-05T12:00:00Z", // 5 days ago
          updated_at: "2026-12-10T11:50:00Z", // 10 minutes ago -> Active
        }),
      ],
      p_stale: [
        makeThread("t_4", "p_stale", {
          created_at: "2026-12-09T11:59:59Z", // >24h ago -> All Projects
          session: {
            id: "s_stale",
            status: "finished",
            started_at: "2026-12-09T11:59:59Z",
            model: "qwen",
          },
        }),
      ],
      p_archived_only: [
        makeThread("t_5", "p_archived_only", {
          created_at: "2026-12-10T11:55:00Z",
          archived_at: "2026-12-10T11:56:00Z", // archived -> does NOT make Active
        }),
      ],
    };

    const grouped = categorizeProjects(
      projects,
      threads,
      {},
      new Set(),
      "",
      undefined,
      undefined,
      nowMs,
    );
    expect(grouped.active.map((p) => p.id)).toEqual([
      "p_recent_created",
      "p_recent_session",
      "p_recent_finished",
      "p_old_active",
    ]);
    expect(grouped.all.map((p) => p.id)).toEqual([
      "p_stale",
      "p_archived_only",
    ]);
  });

  it("persists All Projects collapse preference and auto-expands during search", () => {
    const st = makeMemStorage();
    expect(loadAllProjectsCollapsed(st)).toBe(false);

    saveAllProjectsCollapsed(st, true);
    expect(st.dump()[ALL_PROJECTS_COLLAPSED_KEY]).toBe("true");
    expect(loadAllProjectsCollapsed(st)).toBe(true);

    // Collapsed when filter is empty/whitespace; auto-expanded when filtering.
    expect(isAllProjectsGroupCollapsed(true, "")).toBe(true);
    expect(isAllProjectsGroupCollapsed(true, "   ")).toBe(true);
    expect(isAllProjectsGroupCollapsed(true, "quiet")).toBe(false);
    expect(isAllProjectsGroupCollapsed(false, "")).toBe(false);

    saveAllProjectsCollapsed(st, false);
    expect(st.dump()[ALL_PROJECTS_COLLAPSED_KEY]).toBe("false");
    expect(loadAllProjectsCollapsed(st)).toBe(false);
  });
});

describe("RightRailDrawer render, CSS conformance & top bar cleanliness", () => {
  it("renders zero-width edge pull-tab when collapsed, and full widgets when open", () => {
    const baseProps = {
      onToggleOpen: () => {},
      threads: {},
      live: {},
      tomtes: [],
      threadPulls: {},
      scheduledTasks: {},
      userQuestions: {},
      secretReqs: {},
      selectedThreadId: null,
      highlightLaneId: null,
      laneRefreshKey: 0,
      voice: "",
      voices: [],
      onChangeVoice: () => {},
      onSelectThread: () => {},
      onSelectTomte: () => {},
      onSelectLaneOccupant: () => {},
    };

    const closedHtml = renderToStaticMarkup(
      <RightRailDrawer {...baseProps} open={false} />,
    );
    expect(closedHtml).toContain("data-right-rail-toggle");
    expect(closedHtml).not.toContain("data-right-rail-open");

    const openHtml = renderToStaticMarkup(
      <RightRailDrawer {...baseProps} open={true} />,
    );
    expect(openHtml).toContain('data-right-rail-open="true"');
    expect(openHtml).toContain("LOCAL FLEET");
    expect(openHtml).toContain("All quiet");
    expect(openHtml).toContain("Open PRs &amp; CI");
    expect(openHtml).toContain("Voice Dock");
    expect(openHtml).toContain("Next Up");
  });

  it("rightRail.css obeys conformance law (zero hardcoded hex/rgb/hsl, zero data-theme)", () => {
    const css = rightRailCss.replace(/\/\*[\s\S]*?\*\//g, "");
    expect(css).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
    expect(css).not.toMatch(/\brgba?\(/);
    expect(css).not.toMatch(/\bhsla?\(/);
    expect(css).not.toMatch(/\[data-theme[^\]]*\]\s*\{/);
  });

  it("keeps AppTopBar.tsx free of TPS/telemetry pills or right-rail chrome", () => {
    expect(appTopBarSource).not.toContain("tok/s");
    expect(appTopBarSource).not.toContain("rightRail");
    expect(appTopBarSource).not.toContain("LOCAL FLEET");
  });
});
