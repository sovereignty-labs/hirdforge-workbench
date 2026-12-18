// Frontend PR B tests: collapsible sidebar groups, scheduled partition,
// Tomte thread isolation (sidebarGroups.ts + collectLiveRadarItems).

import { describe, expect, it } from "vitest";

import type { ScheduledTask, Thread } from "./api";
import type { TomteRecord } from "./modesApi";
import {
  ACTIVE_PROJECTS_COLLAPSED_KEY,
  ALL_PROJECTS_COLLAPSED_KEY,
  PINNED_PROJECTS_COLLAPSED_KEY,
  SCHEDULED_SECTION_COLLAPSED_KEY,
  buildTomteThreadIds,
  collectNonTomteScheduledTasks,
  collectScheduledThreads,
  isGroupCollapsed,
  isTomteBoundTask,
  isTomteSubagent,
  loadGroupCollapsed,
  saveGroupCollapsed,
  scheduledTaskSummary,
  sortScheduledThreadsNewestFirst,
  type SidebarGroupId,
} from "./sidebarGroups";
import { collectLiveRadarItems } from "./RailBuiltinWidgets";

// --- helpers -------------------------------------------------------------------

function memStorage(initial: Record<string, string> = {}) {
  const map = new Map(Object.entries(initial));
  return {
    getItem: (k: string) => map.get(k) ?? null,
    setItem: (k: string, v: string) => void map.set(k, v),
    map,
  };
}

function thread(id: string, extra: Partial<Thread> = {}): Thread {
  return {
    id,
    project_id: "p1",
    title: id,
    branch: "main",
    base_branch: "main",
    worktree_path: "/tmp/wt",
    session: null,
    created_at: "2026-01-01T00:00:00Z",
    ...extra,
  } as Thread;
}

function task(id: string, extra: Partial<ScheduledTask> = {}): ScheduledTask {
  return {
    id,
    scheduled_task_id: id,
    project_id: "p1",
    title: id,
    prompt: "run",
    schedule_type: "interval",
    schedule: {},
    enabled: true,
    bind_to_current_thread: false,
    access_mode: "standard",
    harness_id: "native",
    signature_configured: false,
    run_count: 0,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    ...extra,
  } as ScheduledTask;
}

// --- 1. collapsible group persistence --------------------------------------------

describe("sidebar group collapse persistence", () => {
  const groups: [SidebarGroupId, string][] = [
    ["pinned", PINNED_PROJECTS_COLLAPSED_KEY],
    ["active", ACTIVE_PROJECTS_COLLAPSED_KEY],
    ["scheduled", SCHEDULED_SECTION_COLLAPSED_KEY],
    ["all", ALL_PROJECTS_COLLAPSED_KEY],
  ];

  it("every group defaults to expanded with no stored key", () => {
    for (const [gid] of groups) {
      expect(loadGroupCollapsed(gid, memStorage())).toBe(false);
      expect(loadGroupCollapsed(gid, null)).toBe(false);
    }
  });

  it("stores and reloads collapsed state per group under its own key", () => {
    for (const [gid, key] of groups) {
      const st = memStorage();
      saveGroupCollapsed(st, gid, true);
      expect(st.map.get(key)).toBe("true");
      expect(loadGroupCollapsed(gid, st)).toBe(true);
      saveGroupCollapsed(st, gid, false);
      expect(st.map.get(key)).toBe("false");
      expect(loadGroupCollapsed(gid, st)).toBe(false);
    }
  });

  it("keys are distinct so groups never clobber each other", () => {
    const st = memStorage();
    for (const [gid] of groups) saveGroupCollapsed(st, gid, true);
    for (const [, key] of groups) expect(st.map.get(key)).toBe("true");
    expect(new Set(groups.map(([, key]) => key)).size).toBe(4);
  });

  it("survives a throwing storage (private mode)", () => {
    const bad = {
      getItem() {
        throw new Error("denied");
      },
    };
    for (const [gid] of groups) {
      expect(loadGroupCollapsed(gid, bad)).toBe(false);
    }
    expect(() =>
      saveGroupCollapsed(
        {
          setItem() {
            throw new Error("denied");
          },
        },
        "pinned",
        true,
      ),
    ).not.toThrow();
  });

  it("active filter auto-expands every group (same rule for all 4)", () => {
    for (const [, key] of groups) expect(typeof key).toBe("string");
    expect(isGroupCollapsed(true, "")).toBe(true);
    expect(isGroupCollapsed(true, "alpha")).toBe(false);
    expect(isGroupCollapsed(true, "   ")).toBe(true);
  });
});

// --- 2. Tomte thread isolation -----------------------------------------------------

describe("Tomte thread isolation helpers", () => {
  const tomtes = [
    { id: "tomte_1", thread_id: "th_tomte" },
    { id: "tomte_2", thread_id: "" },
  ] as unknown as TomteRecord[];

  it("buildTomteThreadIds collects non-empty thread ids only", () => {
    const ids = buildTomteThreadIds(tomtes);
    expect(ids.has("th_tomte")).toBe(true);
    expect(ids.size).toBe(1);
    expect(buildTomteThreadIds(undefined).size).toBe(0);
  });

  it("isTomteSubagent matches parent or launcher against Tomte threads", () => {
    const tomteIds = buildTomteThreadIds(tomtes);
    expect(
      isTomteSubagent(thread("a", { parent_thread_id: "th_tomte" }), tomteIds),
    ).toBe(true);
    expect(
      isTomteSubagent(
        thread("b", { launched_by_thread_id: "th_tomte" }),
        tomteIds,
      ),
    ).toBe(true);
    expect(
      isTomteSubagent(thread("c", { parent_thread_id: "th_other" }), tomteIds),
    ).toBe(false);
    expect(isTomteSubagent(thread("d"), tomteIds)).toBe(false);
    expect(isTomteSubagent(thread("e"), new Set())).toBe(false);
  });
});

// --- 3. scheduled partition --------------------------------------------------------

describe("scheduled partition", () => {
  it("collects only non-archived kind==='scheduled' threads", () => {
    const threads: Record<string, Thread[]> = {
      p1: [
        thread("s1", { kind: "scheduled" }),
        thread("p1", { kind: "project" }),
        thread("s2", { kind: "scheduled", archived_at: "2026-01-02" }),
      ],
      p2: [thread("s3", { kind: "scheduled" }), thread("t", { kind: "tomte" })],
    };
    const out = collectScheduledThreads(threads);
    expect(out.map((t) => t.id).sort()).toEqual(["s1", "s3"]);
  });

  it("sorts newest activity first", () => {
    const sorted = sortScheduledThreadsNewestFirst([
      thread("old", { created_at: "2026-01-01T00:00:00Z" }),
      thread("new", { created_at: "2026-03-01T00:00:00Z" }),
    ]);
    expect(sorted.map((t) => t.id)).toEqual(["new", "old"]);
  });

  it("isTomteBoundTask only matches Tomte-roster bound threads", () => {
    const tomteIds = buildTomteThreadIds([
      { id: "tomte_1", thread_id: "th_tomte" },
    ] as unknown as TomteRecord[]);
    expect(isTomteBoundTask(task("t1", { bound_thread_id: "th_tomte" }), tomteIds)).toBe(true);
    expect(isTomteBoundTask(task("t2", { bound_thread_id: "th_plain" }), tomteIds)).toBe(false);
    expect(isTomteBoundTask(task("t3"), tomteIds)).toBe(false);
  });

  it("collectNonTomteScheduledTasks excludes Tomte-bound and flags covered threads", () => {
    const tomteIds = buildTomteThreadIds([
      { id: "tomte_1", thread_id: "th_tomte" },
    ] as unknown as TomteRecord[]);
    const entries = collectNonTomteScheduledTasks({
      scheduledTasks: {
        p1: [
          task("tb", { bound_thread_id: "th_tomte" }),
          task("t4", { bound_thread_id: "th_sched_row" }),
          task("t5"),
        ],
      },
      projectLabels: { p1: "Repo One" },
      tomteThreadIds: tomteIds,
      scheduledThreadIds: new Set(["th_sched_row"]),
    });
    expect(entries.map((e) => e.task.id).sort()).toEqual(["t4", "t5"]);
    expect(entries.find((e) => e.task.id === "t4")?.hasThreadRow).toBe(true);
    expect(entries.find((e) => e.task.id === "t5")?.hasThreadRow).toBe(false);
    expect(entries.find((e) => e.task.id === "t5")?.projectLabel).toBe("Repo One");
  });

  it("scheduledTaskSummary renders interval, fixed time, and next-run", () => {
    const interval = scheduledTaskSummary(
      task("i", { schedule: { type: "interval", everyMs: 3_600_000 } }),
    );
    expect(interval.startsWith("every 60m")).toBe(true);

    const legacy = scheduledTaskSummary(
      task("i2", {
        schedule: { type: "interval", every_ms: 3_600_000 } as never,
      }),
    );
    expect(legacy.startsWith("every 60m")).toBe(true);

    const fixed = scheduledTaskSummary(
      task("f", {
        schedule_type: "fixed_time",
        schedule: { type: "fixed_time", timesOfDay: ["08:00", "20:00"] },
      }),
    );
    expect(fixed.startsWith("08:00, 20:00")).toBe(true);

    const upcoming = scheduledTaskSummary(
      task("n", {
        schedule: { type: "interval", everyMs: 600_000 },
        next_run_at: new Date(Date.now() + 7_200_000).toISOString(),
      }),
    );
    expect(upcoming).toContain("next in 2h");
  });
});

// --- 4. collectLiveRadarItems Tomte routing ------------------------------------------

describe("collectLiveRadarItems strict Tomte routing", () => {
  const tomteRoster = [
    {
      id: "tomte_1",
      name: "Val Kyrie",
      role: "worker",
      thread_id: "th_tomte",
      mood: "working",
      pending_holds: 0,
      pending_questions: 0,
      project_ids: ["p1"],
    },
  ] as unknown as TomteRecord[];

  it("never emits a Tomte thread with tomteId: undefined", () => {
    const res = collectLiveRadarItems({
      threads: {
        p1: [
          thread("th_tomte", { kind: "tomte" }),
          thread("th_plain", { subagent_status: "running" }),
        ],
      },
      live: {},
      tomtes: tomteRoster,
    });
    for (const item of res.visible) {
      if (item.threadId === "th_tomte") {
        throw new Error("Tomte thread leaked as a raw thread item");
      }
      if (item.kind === "tomte" && !item.tomteId) {
        throw new Error("tomte item without tomteId");
      }
    }
    const plain = res.visible.find((i) => i.threadId === "th_plain");
    expect(plain).toBeDefined();
    expect(plain?.tomteId).toBeUndefined();
  });

  it("routes a Tomte-roster subagent through its owning Tomte", () => {
    const res = collectLiveRadarItems({
      threads: {
        p1: [
          thread("sub1", {
            is_subagent: true,
            parent_thread_id: "th_tomte",
            subagent_status: "running",
          }),
        ],
      },
      live: {},
      tomtes: tomteRoster,
    });
    const item = res.visible.find((i) => i.threadId === "sub1");
    expect(item).toBeDefined();
    expect(item?.tomteId).toBe("tomte_1");
    expect(item?.kind).toBe("tomte");
  });

  it("emits the Tomte roster item with tomteId even if the thread was seen", () => {
    const res = collectLiveRadarItems({
      threads: {
        p1: [thread("th_tomte", { kind: "project", subagent_status: "running" })],
      },
      live: {},
      tomtes: tomteRoster,
    });
    const tm = res.visible.find((i) => i.tomteId === "tomte_1");
    expect(tm).toBeDefined();
    expect(tm?.kind).toBe("tomte");
  });

  it("skips kind==='chat' threads entirely", () => {
    const res = collectLiveRadarItems({
      threads: {
        p1: [thread("chat1", { kind: "chat", subagent_status: "running" })],
      },
      live: {},
      tomtes: [],
    });
    expect(res.visible.some((i) => i.threadId === "chat1")).toBe(false);
  });
});