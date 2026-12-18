// Tomte Stage 1–8 — pure state engine (Wave 1 / Lane 2).
//
// Mirrors autotileState.ts on purpose: pure reducers returning new state
// objects, no DOM, no timers, no imports. The localStorage hydrate/persist
// pair is SSR-safe and never throws (private mode, quota, disabled storage,
// corrupt JSON all degrade to the default state).

export const MAX_TOMTE_STAGE = 8;
export const TOMTE_STAGE_STORAGE_KEY = "wb.tomteStage.v1";
/** MIME carried on a dragged Tomte card; the grid accepts only this. */
export const TOMTE_DRAG_MIME = "application/x-workbench-tomte";

/**
 * True when a drag event carries a Tomte payload (MIME or plain list).
 * Lives in tomteStageState (pure, tiny) so App.tsx never pulls TomteStageGrid
 * into the main chunk and breaks lazy chunk splitting.
 */
export function isTomteDragEvent(
  types: ArrayLike<string> | DataTransfer | null | undefined,
): boolean {
  if (types == null) return false;
  if (typeof DataTransfer !== "undefined" && types instanceof DataTransfer) {
    return Array.from(types.types).includes(TOMTE_DRAG_MIME);
  }
  return Array.from(types as ArrayLike<string>).includes(TOMTE_DRAG_MIME);
}

export type TomteStageLayoutClass =
  | "cols-1"
  | "cols-2"
  | "cols-3"
  | "cols-4"
  | "cols-6"
  | "cols-8";

export interface TomteStageLayout {
  cols: number;
  rows: number;
  className: TomteStageLayoutClass;
  /** Short human label shown in the toolbar chip. */
  label: string;
}

export interface TomteStageState {
  /** Ordered unique Tomte IDs currently on Stage (0..8). */
  stageIds: string[];
  /** Currently focused staged Tomte ID. */
  focusedId: string | null;
  /** Optional tmux-style zoomed Tomte ID. */
  zoomedId: string | null;
  /** Safe auto-focus toggle (default true). */
  autoFocus: boolean;
}

export interface AddTomteResult {
  state: TomteStageState;
  status: "added" | "already_staged" | "full";
  /** ID to flash in the UI (null when nothing should flash). */
  flashId: string | null;
}

/** Empty stage: nothing staged, nothing focused, auto-focus on. */
export function defaultTomteStageState(): TomteStageState {
  return { stageIds: [], focusedId: null, zoomedId: null, autoFocus: true };
}

/**
 * Grid shape for a staged count. A zoomed tile always takes the whole stage,
 * and 0..1 tiles are likewise single-pane.
 */
export function computeTomteStageLayout(count: number, zoomed: boolean): TomteStageLayout {
  if (zoomed || count <= 1) return { cols: 1, rows: 1, className: "cols-1", label: "Single" };
  if (count === 2) return { cols: 2, rows: 1, className: "cols-2", label: "2×1" };
  if (count === 3) return { cols: 3, rows: 1, className: "cols-3", label: "3×1" };
  if (count === 4) return { cols: 2, rows: 2, className: "cols-4", label: "2×2" };
  if (count <= 6) return { cols: 3, rows: 2, className: "cols-6", label: "3×2" };
  return { cols: 4, rows: 2, className: "cols-8", label: "4×2" };
}

/**
 * Toolbar capacity label (Wave 3C). Calm by default — "1 tile" / "3 tiles" —
 * and only surfaces the cap ("6 / 8 tiles") once the stage is genuinely near
 * the limit (count >= max - 2, i.e. the last two free slots).
 */
export function formatStageCountLabel(count: number, max: number = MAX_TOMTE_STAGE): string {
  const n = Math.max(0, Math.floor(count));
  const cap = Math.max(1, Math.floor(max));
  const plural = n === 1 ? "tile" : "tiles";
  return n >= cap - 2 ? `${n} / ${cap} ${plural}` : `${n} ${plural}`;
}

/**
 * Stage a Tomte. One tile per Tomte is strict: a duplicate focuses the
 * existing tile (and un-zooms it so the operator actually sees it) and reports
 * `already_staged` with a flash ID; a full stage reports `full`.
 */
export function addTomteToStage(state: TomteStageState, tomteId: string): AddTomteResult {
  const id = typeof tomteId === "string" ? tomteId.trim() : "";
  if (id === "") return { state, status: "already_staged", flashId: null };
  if (state.stageIds.includes(id)) {
    return {
      status: "already_staged",
      state: { ...state, focusedId: id, zoomedId: null },
      flashId: id,
    };
  }
  if (state.stageIds.length >= MAX_TOMTE_STAGE) {
    return { state, status: "full", flashId: null };
  }
  return {
    status: "added",
    state: { ...state, stageIds: [...state.stageIds, id], focusedId: id, zoomedId: null },
    flashId: id,
  };
}

/**
 * First tile-drop of a session. Starting from a non-tiled stage the drag
 * target seeds the pair [currently selected, dropped]; the target Tomte is
 * never staged twice, and with no clean source to pair with the dropped
 * Tomte is simply staged — never a broken 1-tile phantom.
 */
export function enterTomteStageWithPair(
  state: TomteStageState,
  firstId: string | null,
  secondId: string,
): AddTomteResult {
  const target = typeof secondId === "string" ? secondId.trim() : "";
  if (target === "") return { state, status: "already_staged", flashId: null };
  if (state.stageIds.includes(target)) {
    return {
      status: "already_staged",
      state: { ...state, focusedId: target, zoomedId: null },
      flashId: target,
    };
  }
  const source = typeof firstId === "string" ? firstId.trim() : "";
  if (source !== "" && source !== target && !state.stageIds.includes(source)) {
    // Respect the cap: a full stage never seeds a fresh pair on top.
    if (state.stageIds.length >= MAX_TOMTE_STAGE) {
      return { state, status: "full", flashId: null };
    }
    return {
      status: "added",
      state: { ...state, stageIds: [source, target], focusedId: target, zoomedId: null },
      flashId: target,
    };
  }
  // No clean source to pair with (nothing selected, the very selected Tomte
  // was dropped, or the source is already a tile): plain add — the cap is
  // enforced inside addTomteToStage.
  return addTomteToStage(state, target);
}

/**
 * Unstage a Tomte. A 2→1 removal collapses the stage to empty (Projects
 * removeTile parity: one tile is single-stream, never a stuck 1-tile grid —
 * the survivor's inspector takes over). Otherwise focus shifts to the nearest
 * remaining tile.
 */
export function removeTomteFromStage(state: TomteStageState, tomteId: string): TomteStageState {
  const id = typeof tomteId === "string" ? tomteId.trim() : "";
  const remaining = state.stageIds.filter((t) => t !== id);
  if (remaining.length <= 1) {
    return { ...state, stageIds: [], focusedId: null, zoomedId: null };
  }
  const index = state.stageIds.indexOf(id);
  let focusedId = state.focusedId;
  if (
    state.focusedId === id ||
    state.focusedId === null ||
    !remaining.includes(state.focusedId)
  ) {
    const fallback = remaining[Math.min(index, remaining.length - 1)];
    focusedId = remaining.includes(fallback ?? "") ? (fallback ?? null) : remaining[0];
  }
  const zoomedId = state.zoomedId === id ? null : state.zoomedId;
  return { ...state, stageIds: remaining, focusedId, zoomedId };
}

/** Focus an existing tile. An unknown ID changes nothing. */
export function focusStageTomte(state: TomteStageState, tomteId: string): TomteStageState {
  if (!state.stageIds.includes(tomteId)) return state;
  if (state.focusedId === tomteId) return state;
  return { ...state, focusedId: tomteId };
}

/** Focus by 1-based stage position (Alt+1..Alt+8). */
export function focusStageIndex(state: TomteStageState, oneBasedIndex: number): TomteStageState {
  const index = oneBasedIndex - 1;
  const id = state.stageIds[index];
  if (id === undefined) return state;
  return focusStageTomte(state, id);
}

/**
 * Reorder a tile onto another position (drag-to-reorder inside the stage).
 * Unknown ids leave the state untouched.
 */
export function reorderStageTomtes(
  state: TomteStageState,
  fromId: string,
  toId: string,
): TomteStageState {
  if (fromId === toId) return state;
  const from = state.stageIds.indexOf(fromId);
  const to = state.stageIds.indexOf(toId);
  if (from < 0 || to < 0) return state;
  const stageIds = [...state.stageIds];
  stageIds.splice(from, 1);
  stageIds.splice(to, 0, fromId);
  if (stageIds.every((id, i) => id === state.stageIds[i])) return state;
  return { ...state, stageIds };
}

/** Zoom a tile (tmux-style). Zooming again clears the zoom. */
export function toggleZoomStageTomte(state: TomteStageState, tomteId: string): TomteStageState {
  if (!state.stageIds.includes(tomteId)) return state;
  if (state.zoomedId === tomteId) return { ...state, zoomedId: null };
  return { ...state, zoomedId: tomteId, focusedId: tomteId };
}

/** Auto-focus toggle. */
export function setStageAutoFocus(state: TomteStageState, enabled: boolean): TomteStageState {
  if (state.autoFocus === enabled) return state;
  return { ...state, autoFocus: enabled };
}

/** Drop tiles whose Tomtes are gone (deleted/archived), then re-settle focus.
 *  A stage reduced to 0–1 survivors collapses to empty (no ghost 1-tile stage). */
export function pruneMissingTomtes(
  state: TomteStageState,
  validIds: ReadonlySet<string>,
): TomteStageState {
  const stageIds = state.stageIds.filter((id) => validIds.has(id));
  if (stageIds.length <= 1) {
    if (
      state.stageIds.length === 0 &&
      state.focusedId === null &&
      state.zoomedId === null
    ) {
      return state;
    }
    return { ...state, stageIds: [], focusedId: null, zoomedId: null };
  }
  if (stageIds.length === state.stageIds.length) {
    if (state.zoomedId !== null && !validIds.has(state.zoomedId)) {
      return { ...state, zoomedId: null };
    }
    return state;
  }
  const focusedId =
    state.focusedId !== null && validIds.has(state.focusedId)
      ? state.focusedId
      : stageIds[0] ?? null;
  const zoomedId =
    state.zoomedId !== null && validIds.has(state.zoomedId) ? state.zoomedId : null;
  return { ...state, stageIds, focusedId, zoomedId };
}

function storage(): Storage | null {
  try {
    if (typeof localStorage === "undefined" || localStorage === null) return null;
    void localStorage.length; // cheapest availability probe
    return localStorage;
  } catch {
    return null;
  }
}

/**
 * Coerce an unknown parsed blob into a valid state: deduplicated, capped,
 * and with focus/zoom validated against the surviving stage IDs. A 1-tile
 * ghost state collapses to empty (single-Tomte view owns 1 Tomte).
 */
export function normalizeTomteStageState(raw: unknown): TomteStageState {
  const base = defaultTomteStageState();
  if (typeof raw !== "object" || raw === null) return base;
  const record = raw as Record<string, unknown>;
  const stageIds: string[] = [];
  if (Array.isArray(record.stageIds)) {
    for (const entry of record.stageIds) {
      if (typeof entry !== "string") continue;
      const id = entry.trim();
      if (id === "" || stageIds.includes(id)) continue;
      stageIds.push(id);
      if (stageIds.length >= MAX_TOMTE_STAGE) break;
    }
  }
  if (stageIds.length <= 1) {
    return {
      stageIds: [],
      focusedId: null,
      zoomedId: null,
      autoFocus: record.autoFocus !== false,
    };
  }
  const focusedId =
    typeof record.focusedId === "string" && stageIds.includes(record.focusedId)
      ? record.focusedId
      : stageIds[0] ?? null;
  const zoomedId =
    typeof record.zoomedId === "string" && stageIds.includes(record.zoomedId)
      ? record.zoomedId
      : null;
  return { stageIds, focusedId, zoomedId, autoFocus: record.autoFocus !== false };
}

/** Hydrate the stage. Any problem yields the default state. */
export function loadTomteStageState(): TomteStageState {
  const s = storage();
  if (s === null) return defaultTomteStageState();
  try {
    const text = s.getItem(TOMTE_STAGE_STORAGE_KEY);
    if (text === null || text === "") return defaultTomteStageState();
    return normalizeTomteStageState(JSON.parse(text));
  } catch {
    return defaultTomteStageState();
  }
}

/** Persist the stage. Any storage failure no-ops silently. */
export function saveTomteStageState(state: TomteStageState): void {
  const s = storage();
  if (s === null) return;
  try {
    s.setItem(TOMTE_STAGE_STORAGE_KEY, JSON.stringify(normalizeTomteStageState(state)));
  } catch {
    // Quota or disabled storage: the layout is simply not persisted.
  }
}