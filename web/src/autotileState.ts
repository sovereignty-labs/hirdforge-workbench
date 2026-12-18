// Multi-Stream Autotile Cockpit — pure state engine (Wave 1 / Lane 1).
//
// Everything here is pure and framework-free: reducers return new state
// objects, no DOM, no timers, no imports. The one side-effecting pair is the
// localStorage hydrate/persist helpers, which are SSR-safe and never throw
// (private mode, quota, disabled storage, corrupt JSON all degrade to the
// default state).

export const MAX_AUTOTILE_PANES = 8;
export const AUTOTILE_STORAGE_KEY = "wb.autotile.v1";
export const AUTOTILE_DRAG_MIME = "application/x-workbench-thread";

export type AutotileGridClass = "cols-1" | "cols-2" | "cols-4" | "cols-6" | "cols-8";

export interface AutotileGridLayout {
  cols: number;
  rows: number;
  className: AutotileGridClass;
}

export interface AutotileState {
  /** Ordered unique thread IDs currently tiled (0..8). */
  tileIds: string[];
  /** Currently focused tiled thread ID. */
  focusedId: string | null;
  /** Optional tmux-style zoomed tile ID. */
  zoomedId: string | null;
  /** Safe auto-focus toggle (default true). */
  autoFocus: boolean;
}

export interface AutotileSignal {
  threadId: string;
  /** Held decision, pending question, pending secret, or failed turn. */
  hasAlert: boolean;
  /** Monotonic timestamp/counter when the alert became active. */
  alertSeq: number;
  /** Monotonic timestamp/counter when the turn transitioned to finished/idle. */
  finishedSeq: number;
}

export interface AddTileResult {
  state: AutotileState;
  status: "added" | "duplicate" | "full";
}

export interface AutoFocusOptions {
  composerHasText: boolean;
  isUserTyping: boolean;
  lastHandledAlertSeq: number;
  lastHandledFinishedSeq: number;
}

export interface AutoFocusPick {
  threadId: string;
  reason: "alert" | "finished";
  seq: number;
}

/** Empty cockpit: nothing tiled, nothing focused, auto-focus on. */
export function defaultAutotileState(): AutotileState {
  return { tileIds: [], focusedId: null, zoomedId: null, autoFocus: true };
}

/**
 * Grid shape for a tile count. A zoomed tile always takes the whole canvas,
 * and 0..1 tiles are likewise single-pane.
 */
export function computeGridLayout(tileCount: number, zoomed: boolean): AutotileGridLayout {
  if (zoomed || tileCount <= 1) return { cols: 1, rows: 1, className: "cols-1" };
  if (tileCount === 2) return { cols: 2, rows: 1, className: "cols-2" };
  if (tileCount <= 4) return { cols: 2, rows: 2, className: "cols-4" };
  if (tileCount <= 6) return { cols: 3, rows: 2, className: "cols-6" };
  return { cols: 4, rows: 2, className: "cols-8" };
}

/**
 * First tile-drop of a session. Starting from single-stream, the drag target
 * seeds the pair; the source thread is never tiled twice, and anything else
 * falls through to plain addTile.
 */
export function enterTiledWithPair(
  state: AutotileState,
  currentThreadId: string | null,
  droppedThreadId: string,
): AddTileResult {
  if (state.tileIds.length > 1) return addTile(state, droppedThreadId);
  const source = typeof currentThreadId === "string" ? currentThreadId.trim() : "";
  const target = typeof droppedThreadId === "string" ? droppedThreadId.trim() : "";
  if (target === "") return addTile(state, droppedThreadId);
  if (source !== "" && source !== target) {
    return {
      status: "added",
      state: { ...state, tileIds: [source, target], focusedId: target, zoomedId: null },
    };
  }
  if (source === target) {
    // Same thread dragged into its own cockpit: focus it, never duplicate.
    return { status: "duplicate", state: { ...state, focusedId: target, zoomedId: null } };
  }
  return addTile(state, droppedThreadId);
}

/**
 * Append a tile. One pane per thread is strict: a duplicate focuses the
 * existing pane (and un-zooms it so the operator can see it) instead of
 * tiling the same stream twice.
 */
export function addTile(state: AutotileState, threadId: string): AddTileResult {
  const id = typeof threadId === "string" ? threadId.trim() : "";
  if (id === "") return { state, status: "duplicate" };
  if (state.tileIds.includes(id)) {
    return {
      status: "duplicate",
      // Un-zoom so the operator actually sees the pane they just aimed at.
      state: { ...state, focusedId: id, zoomedId: null },
    };
  }
  if (state.tileIds.length >= MAX_AUTOTILE_PANES) return { state, status: "full" };
  return {
    status: "added",
    state: { ...state, tileIds: [...state.tileIds, id], focusedId: id, zoomedId: null },
  };
}

/**
 * Drop a tile. Below two tiles the cockpit collapses to a clean single-stream
 * state; otherwise focus shifts to the nearest remaining pane.
 */
export function removeTile(state: AutotileState, threadId: string): AutotileState {
  const id = typeof threadId === "string" ? threadId.trim() : "";
  const remaining = state.tileIds.filter((t) => t !== id);
  if (remaining.length <= 1) {
    return { ...state, tileIds: remaining, focusedId: remaining[0] ?? null, zoomedId: null };
  }
  const index = state.tileIds.indexOf(id);
  let focusedId = state.focusedId;
  if (state.focusedId === id || state.focusedId === null || !remaining.includes(state.focusedId)) {
    // Prefer the tile that took the removed one's place, else the first pane.
    const fallback = remaining[Math.min(index, remaining.length - 1)];
    focusedId = remaining.includes(fallback ?? "") ? (fallback ?? null) : remaining[0];
  }
  const zoomedId = state.zoomedId === id ? null : state.zoomedId;
  return { ...state, tileIds: remaining, focusedId, zoomedId };
}

/** Focus an existing tile. An unknown ID changes nothing. */
export function focusTile(state: AutotileState, threadId: string): AutotileState {
  if (!state.tileIds.includes(threadId)) return state;
  if (state.focusedId === threadId) return state;
  return { ...state, focusedId: threadId };
}

/** Focus by 1-based tile position (Alt+1..Alt+8). */
export function focusTileByIndex(state: AutotileState, oneBasedIndex: number): AutotileState {
  const index = oneBasedIndex - 1;
  const id = state.tileIds[index];
  if (id === undefined) return state;
  return focusTile(state, id);
}

/** Zoom a tile (tmux-style). Zooming again clears the zoom. */
export function toggleZoomTile(state: AutotileState, threadId: string): AutotileState {
  if (!state.tileIds.includes(threadId)) return state;
  if (state.zoomedId === threadId) return { ...state, zoomedId: null };
  return { ...state, zoomedId: threadId, focusedId: threadId };
}

/** Auto-focus toggle. */
export function setAutoFocus(state: AutotileState, enabled: boolean): AutotileState {
  if (state.autoFocus === enabled) return state;
  return { ...state, autoFocus: enabled };
}

/** Leave the cockpit: the focused thread stays focused, panes go away. */
export function exitTiledMode(state: AutotileState): AutotileState {
  return { ...state, tileIds: [], zoomedId: null };
}

/** Drop tiles whose threads are gone (deleted/archived), then re-settle focus. */
export function pruneMissingTiles(
  state: AutotileState,
  validIds: ReadonlySet<string>,
): AutotileState {
  const tileIds = state.tileIds.filter((id) => validIds.has(id));
  if (tileIds.length === state.tileIds.length) {
    if (state.zoomedId !== null && !validIds.has(state.zoomedId)) {
      return { ...state, zoomedId: null };
    }
    return state;
  }
  const focusedId =
    state.focusedId !== null && validIds.has(state.focusedId) ? state.focusedId : tileIds[0] ?? null;
  const zoomedId = state.zoomedId !== null && validIds.has(state.zoomedId) ? state.zoomedId : null;
  return { ...state, tileIds, focusedId, zoomedId };
}

/**
 * Which pane should auto-focus next, or null. Alerts beat finished turns; the
 * composer and typing suppress all switching so focus never yanks the
 * operator's input.
 */
export function pickAutoFocusTarget(
  state: AutotileState,
  signals: ReadonlyArray<AutotileSignal>,
  opts: AutoFocusOptions,
): AutoFocusPick | null {
  if (!state.autoFocus || opts.composerHasText || opts.isUserTyping) return null;
  if (state.tileIds.length <= 1) return null;
  const tiled = state.tileIds.filter((id) => id !== state.focusedId);
  if (tiled.length === 0) return null;
  const tiledSet = new Set(tiled);
  let alert: AutoFocusPick | null = null;
  let finished: AutoFocusPick | null = null;
  for (const signal of signals) {
    if (!tiledSet.has(signal.threadId)) continue;
    if (signal.hasAlert && signal.alertSeq > opts.lastHandledAlertSeq) {
      if (alert === null || signal.alertSeq > alert.seq) {
        alert = { threadId: signal.threadId, reason: "alert", seq: signal.alertSeq };
      }
    }
    if (signal.finishedSeq > opts.lastHandledFinishedSeq) {
      if (finished === null || signal.finishedSeq > finished.seq) {
        finished = { threadId: signal.threadId, reason: "finished", seq: signal.finishedSeq };
      }
    }
  }
  return alert ?? finished;
}

function storage(): Storage | null {
  try {
    if (typeof localStorage === "undefined" || localStorage === null) return null;
    // Touching a property is the cheapest availability probe; some browsers
    // throw on access itself (sandboxed frames, disabled storage).
    void localStorage.length;
    return localStorage;
  } catch {
    return null;
  }
}

/**
 * Coerce an unknown parsed blob into a valid state: deduplicated, capped,
 * and with focus/zoom validated against the surviving tile IDs.
 */
export function normalizeAutotileState(raw: unknown): AutotileState {
  const base = defaultAutotileState();
  if (typeof raw !== "object" || raw === null) return base;
  const record = raw as Record<string, unknown>;
  const tileIds: string[] = [];
  if (Array.isArray(record.tileIds)) {
    for (const entry of record.tileIds) {
      if (typeof entry !== "string") continue;
      const id = entry.trim();
      if (id === "" || tileIds.includes(id)) continue;
      tileIds.push(id);
      if (tileIds.length >= MAX_AUTOTILE_PANES) break;
    }
  }
  const focusedId =
    typeof record.focusedId === "string" && tileIds.includes(record.focusedId)
      ? record.focusedId
      : tileIds[0] ?? null;
  const zoomedId =
    typeof record.zoomedId === "string" && tileIds.includes(record.zoomedId)
      ? record.zoomedId
      : null;
  return { tileIds, focusedId, zoomedId, autoFocus: record.autoFocus !== false };
}

/** Hydrate the cockpit. Any problem (SSR, private mode, corrupt JSON) yields the default state. */
export function loadAutotileState(): AutotileState {
  const s = storage();
  if (s === null) return defaultAutotileState();
  try {
    const text = s.getItem(AUTOTILE_STORAGE_KEY);
    if (text === null || text === "") return defaultAutotileState();
    return normalizeAutotileState(JSON.parse(text));
  } catch {
    return defaultAutotileState();
  }
}

/** Persist the cockpit. Any storage failure no-ops silently. */
export function saveAutotileState(state: AutotileState): void {
  const s = storage();
  if (s === null) return;
  try {
    s.setItem(AUTOTILE_STORAGE_KEY, JSON.stringify(normalizeAutotileState(state)));
  } catch {
    // Quota or disabled storage: the layout is simply not persisted.
  }
}
