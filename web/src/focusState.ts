// Sticky focus (Tomte UX Simplification & Sticky Focus): the operator's last
// active selections — Tomte, project, thread — persist to localStorage so a
// reload, tab switch, or a background refresh never randomly moves focus.
//
// Pure module: storage is injected (StorageLike), no DOM access at module
// load, and every failure path degrades to null/keep.

/** localStorage keys for the sticky focus trio. */
export const LAST_TOMTE_ID_KEY = "wb.lastTomteId";
export const LAST_PROJECT_ID_KEY = "wb.lastProjectId";
export const LAST_THREAD_ID_KEY = "wb.lastThreadId";

export interface FocusStorageLike {
  getItem(key: string): string | null;
  setItem?(key: string, value: string): void;
  removeItem?(key: string): void;
}

function readKey(
  storage: FocusStorageLike | null | undefined,
  key: string,
): string | null {
  if (!storage) return null;
  try {
    const v = storage.getItem(key);
    if (typeof v === "string" && v.trim() !== "") return v;
  } catch {
    // storage unavailable (private mode) — nothing to restore
  }
  return null;
}

function writeKey(
  storage: FocusStorageLike | null | undefined,
  key: string,
  value: string | null,
): void {
  if (!storage || typeof storage.setItem !== "function") return;
  try {
    if (value === null) {
      if (typeof storage.removeItem === "function") storage.removeItem(key);
    } else {
      storage.setItem(key, value);
    }
  } catch {
    // Ignore restricted/quota storage failures — focus simply does not persist.
  }
}

/** Load the last selected Tomte id, or null when unset/garbage. */
export function loadLastTomteId(
  storage: FocusStorageLike | null | undefined,
): string | null {
  return readKey(storage, LAST_TOMTE_ID_KEY);
}

/** Persist (or clear) the last selected Tomte id. */
export function saveLastTomteId(
  storage: FocusStorageLike | null | undefined,
  id: string | null,
): void {
  writeKey(storage, LAST_TOMTE_ID_KEY, id);
}

/** Load the last selected project id, or null. */
export function loadLastProjectId(
  storage: FocusStorageLike | null | undefined,
): string | null {
  return readKey(storage, LAST_PROJECT_ID_KEY);
}

/** Persist (or clear) the last selected project id. */
export function saveLastProjectId(
  storage: FocusStorageLike | null | undefined,
  id: string | null,
): void {
  writeKey(storage, LAST_PROJECT_ID_KEY, id);
}

/** Load the last selected thread id, or null. */
export function loadLastThreadId(
  storage: FocusStorageLike | null | undefined,
): string | null {
  return readKey(storage, LAST_THREAD_ID_KEY);
}

/** Persist (or clear) the last selected thread id. */
export function saveLastThreadId(
  storage: FocusStorageLike | null | undefined,
  id: string | null,
): void {
  writeKey(storage, LAST_THREAD_ID_KEY, id);
}

export interface RestorableThread {
  id: string;
  kind?: string;
}

/**
 * Decide whether a persisted (project, thread) pair may be restored after a
 * reload. Rules:
 *  - both ids must resolve inside the freshly loaded data;
 *  - the thread must belong to that project;
 *  - a `tomte`/`chat` thread is never restored into Projects (Tomtes/Chat
 *    isolation: those threads route to their own modes instead).
 */
export function restoreProjectThread(
  savedProjectId: string | null,
  savedThreadId: string | null,
  projectIds: readonly string[],
  threadLists: Record<string, readonly RestorableThread[]>,
): { projectId: string | null; threadId: string | null } {
  if (
    savedProjectId === null ||
    savedThreadId === null ||
    !projectIds.includes(savedProjectId)
  ) {
    return { projectId: null, threadId: null };
  }
  const list = threadLists[savedProjectId];
  if (!list) return { projectId: null, threadId: null };
  const thread = list.find((t) => t.id === savedThreadId);
  if (!thread) return { projectId: null, threadId: null };
  if (thread.kind === "tomte" || thread.kind === "chat") {
    return { projectId: null, threadId: null };
  }
  return { projectId: savedProjectId, threadId: savedThreadId };
}

export interface TomteReconcileOptions {
  /** The currently selected Tomte id (may be null). */
  current: string | null;
  /** The freshly fetched Tomte list. */
  list: readonly { id: string }[];
  /** The persisted wb.lastTomteId (may be null). */
  lastSaved: string | null;
}

/**
 * Pure decision for `refreshTomtes`: never switch away from a currently
 * selected Tomte that still exists in the list. When the current id is gone,
 * fall back to the last saved id if it still exists, and ONLY to list[0]
 * when neither is in the list.
 */
export function reconcileSelectedTomte(
  opts: TomteReconcileOptions,
): string | null {
  const { current, list, lastSaved } = opts;
  if (current !== null && list.some((t) => t.id === current)) return current;
  if (lastSaved !== null && list.some((t) => t.id === lastSaved))
    return lastSaved;
  return list[0]?.id ?? null;
}
