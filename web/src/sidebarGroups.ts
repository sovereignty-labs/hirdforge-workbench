// sidebarGroups — pure helpers for the left-hand Projects sidebar groups
// (Frontend PR B): collapsible state per group (`pinned`, `active`,
// `scheduled`, `all`) persisted to localStorage, plus the Tomte / scheduled
// thread partition rules shared by the project trees and the Scheduled
// section.

import type { ScheduledTask, Thread } from "./api";
import type { TomteRecord } from "./modesApi";

// --- Collapse-state persistence ------------------------------------------------

export const ALL_PROJECTS_COLLAPSED_KEY = "wb.allProjectsCollapsed";
export const PINNED_PROJECTS_COLLAPSED_KEY = "wb.pinnedProjectsCollapsed";
export const ACTIVE_PROJECTS_COLLAPSED_KEY = "wb.activeProjectsCollapsed";
export const SCHEDULED_SECTION_COLLAPSED_KEY = "wb.scheduledSectionCollapsed";

export type SidebarGroupId = "pinned" | "active" | "scheduled" | "all";

export type SidebarStorage = {
  getItem(key: string): string | null;
} | null | undefined;

export type SidebarWritableStorage = {
  setItem(key: string, value: string): void;
} | null | undefined;

const COLLAPSE_KEYS: Record<SidebarGroupId, string> = {
  pinned: PINNED_PROJECTS_COLLAPSED_KEY,
  active: ACTIVE_PROJECTS_COLLAPSED_KEY,
  scheduled: SCHEDULED_SECTION_COLLAPSED_KEY,
  all: ALL_PROJECTS_COLLAPSED_KEY,
};

/** Every group defaults to expanded when the key is missing or unreadable. */
export function loadGroupCollapsed(
  groupId: SidebarGroupId,
  storage?: SidebarStorage,
): boolean {
  if (!storage) return false;
  try {
    return storage.getItem(COLLAPSE_KEYS[groupId]) === "true";
  } catch {
    return false;
  }
}

export function saveGroupCollapsed(
  storage: SidebarWritableStorage,
  groupId: SidebarGroupId,
  collapsed: boolean,
): void {
  if (!storage) return;
  try {
    storage.setItem(
      COLLAPSE_KEYS[groupId],
      collapsed ? "true" : "false",
    );
  } catch {
    // Restricted storage: collapse state stays session-only.
  }
}

/**
 * Effective collapse state for one group: an active filter auto-expands every
 * group (same rule the `All Projects` group always had), otherwise the stored
 * preference wins.
 */
export function isGroupCollapsed(
  collapsedPref: boolean,
  filterText: string,
): boolean {
  if (filterText.trim().length > 0) return false;
  return collapsedPref;
}

// --- Tomte thread isolation ----------------------------------------------------

/** The set of backing thread ids for every known Tomte. */
export function buildTomteThreadIds(
  tomtes: readonly Pick<TomteRecord, "thread_id">[] | undefined,
): Set<string> {
  const out = new Set<string>();
  for (const tm of tomtes ?? []) {
    const tid = tm.thread_id?.trim();
    if (tid) out.add(tid);
  }
  return out;
}

/** True when the thread itself is a Tomte's thread (kind or Tomte roster). */
export function isTomteThread(
  t: Pick<Thread, "id" | "kind"> | null | undefined,
  tomteThreadIds?: ReadonlySet<string>,
): boolean {
  if (!t) return false;
  if (t.kind === "tomte") return true;
  return Boolean(tomteThreadIds?.has(t.id));
}

/**
 * True when the thread is a subagent (task-tool child or otherwise launched
 * descendant) whose parent/launcher is a Tomte thread: those belong strictly
 * to Tomtes and must never leak into the Projects sidebar.
 */
export function isTomteSubagent(
  t: Pick<Thread, "parent_thread_id" | "launched_by_thread_id">,
  tomteThreadIds?: ReadonlySet<string>,
): boolean {
  if (!tomteThreadIds || tomteThreadIds.size === 0) return false;
  const parent = t.parent_thread_id?.trim();
  if (parent && tomteThreadIds.has(parent)) return true;
  const launcher = t.launched_by_thread_id?.trim();
  if (launcher && tomteThreadIds.has(launcher)) return true;
  return false;
}

// --- Scheduled partition -------------------------------------------------------

/** Only non-archived scheduled-run threads count for the Scheduled section. */
export function collectScheduledThreads(
  threads: Readonly<Record<string, Thread[]>>,
): Thread[] {
  const out: Thread[] = [];
  for (const list of Object.values(threads)) {
    for (const t of list) {
      if (t.kind !== "scheduled" || t.archived_at) continue;
      out.push(t);
    }
  }
  return out;
}

/** Newest activity first by created_at (falls back to the raw id order). */
export function sortScheduledThreadsNewestFirst(threads: Thread[]): Thread[] {
  return [...threads].sort(
    (a, b) =>
      (b.created_at ?? "").localeCompare(a.created_at ?? "") ||
      b.id.localeCompare(a.id),
  );
}

/** A task belongs to Tomtes when its bound thread is a Tomte's thread. */
export function isTomteBoundTask(
  task: ScheduledTask,
  tomteThreadIds?: ReadonlySet<string>,
): boolean {
  const bound = task.bound_thread_id?.trim();
  if (!bound) return false;
  return Boolean(tomteThreadIds?.has(bound));
}

export interface ScheduledTaskEntry {
  task: ScheduledTask;
  projectLabel: string;
  /** True when a scheduled-run thread already covers this task's bound thread. */
  hasThreadRow: boolean;
}

/**
 * Non-Tomte scheduled tasks across loaded projects for the Scheduled section:
 * Tomte-bound tasks are excluded, and tasks whose bound thread already has a
 * `kind === "scheduled"` row are flagged `hasThreadRow` so the section can
 * avoid double-listing them.
 */
export function collectNonTomteScheduledTasks(params: {
  scheduledTasks: Readonly<Record<string, ScheduledTask[] | undefined>>;
  projectLabels?: Readonly<Record<string, string>>;
  tomteThreadIds?: ReadonlySet<string>;
  scheduledThreadIds?: ReadonlySet<string>;
}): ScheduledTaskEntry[] {
  const out: ScheduledTaskEntry[] = [];
  for (const [pid, list] of Object.entries(params.scheduledTasks)) {
    for (const task of list ?? []) {
      if (isTomteBoundTask(task, params.tomteThreadIds)) continue;
      const bound = task.bound_thread_id?.trim() || "";
      out.push({
        task,
        projectLabel: params.projectLabels?.[pid] ?? pid,
        hasThreadRow: Boolean(bound && params.scheduledThreadIds?.has(bound)),
      });
    }
  }
  return out;
}

 /** Human summary for a task row (schedule summary, next run when known). */
export function scheduledTaskSummary(task: ScheduledTask): string {
  // The API type is camelCase (ScheduleSpec); tolerate snake_case too since
  // older cached payloads may carry it.
  const sched = task.schedule as
    | {
        everyMs?: number;
        every_ms?: number;
        timeOfDay?: string;
        time_of_day?: string;
        timesOfDay?: string[];
        times_of_day?: string[];
      }
    | undefined;
  const everyMs = sched?.everyMs ?? sched?.every_ms;
  const timeOfDay = sched?.timeOfDay ?? sched?.time_of_day;
  const timesOfDay = sched?.timesOfDay ?? sched?.times_of_day;
  let base: string = task.schedule_type;
  if (task.schedule_type === "interval" && everyMs) {
    base = `every ${Math.round(everyMs / 60_000)}m`;
  } else if (
    task.schedule_type === "fixed_time" &&
    (timeOfDay || timesOfDay?.length)
  ) {
    base = timesOfDay?.length
      ? timesOfDay.join(", ")
      : timeOfDay || "fixed time";
  }
  if (task.next_run_at) {
    const ms = Date.parse(task.next_run_at);
    if (Number.isFinite(ms)) {
      const nowMs = Date.now();
      const diffSec = Math.round((ms - nowMs) / 1000);
      const when =
        diffSec <= 0
          ? "due now"
          : diffSec < 60
            ? `in ${diffSec}s`
            : diffSec < 3600
              ? `in ${Math.floor(diffSec / 60)}m`
              : diffSec < 86_400
                ? `in ${Math.floor(diffSec / 3600)}h`
                : `in ${Math.floor(diffSec / 86_400)}d`;
      return `${base} · next ${when}`;
    }
  }
  return base;
}