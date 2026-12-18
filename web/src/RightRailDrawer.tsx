// RightRailDrawer — Pop-Out Right-Hand Sidebar (Track U2).
//
// Features:
//   - Zero layout width when collapsed; toggled via `]` hotkey or subtle edge
//     pull-tab on the right edge of the workspace (NOT in the top header bar!).
//   - Remembers open/closed state and built-in widget order/visibility in localStorage.
//   - Customize drawer/popover: toggle + reorder built-in & custom widgets,
//     Import `.wb-widget.json`, Export custom widgets, or open "Create with Agent".
//   - Hosts LaneTelemetryWidget (hero gizmo), 4 bounded built-in companion
//     widgets, and sandboxed CustomWidgetHost widgets.

import type { ReactNode, ReactElement, DragEvent } from "react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type {
  ScheduledTask,
  SecretRequest,
  Thread,
  ThreadPullsResponse,
  UserQuestion,
} from "./api";
import { SlidersIcon } from "./appIcons";
import {
  buildWidgetExportJson,
  CustomWidgetHost,
  WidgetBuilderModal,
  type WidgetBridgeSnapshot,
} from "./CustomWidgetHost";
import { LaneTelemetryWidget } from "./LaneTelemetryWidget";
import {
  RIGHT_RAIL_OPEN_KEY,
  loadRightRailOpen,
  saveRightRailOpen,
  shouldHandleDrawerHotkey,
  type StorageLike,
} from "./liveState";
import type { ThreadLiveStatus } from "./liveStore";
import type { TomteRecord } from "./modesApi";
import {
  CompactVoiceDockWidget,
  LiveRadarWidget,
  NextUpWidget,
  OpenPrsWidget,
} from "./RailBuiltinWidgets";
import type { VoiceOption } from "./voiceApi";
import { useVoiceStatus } from "./VoiceContext";
import {
  widgetsApi,
  type CreateRailWidgetRequest,
  type ExportedWidgetBundle,
  type LaneOccupant,
  type LanesCapacityResponse,
  type RailWidget,
} from "./widgetsApi";
import "./rightRail.css";

export const RIGHT_RAIL_CONFIG_KEY = "wb.rightRailWidgetsConfig";
// Custom-widget pin state is client chrome: a set of widget ids pinned to the
// top of the Custom Bar. Built-in pin state lives inside RIGHT_RAIL_CONFIG_KEY.
export const RIGHT_RAIL_PINNED_KEY = "wb.rightRailPinnedCustom";
// Unified order across ALL Custom Bar widgets (built-ins + custom), so drag
// reordering can mix them freely. Pinned widgets stay locked on top regardless.
export const RIGHT_RAIL_ORDER_KEY = "wb.rightRailWidgetOrder";
export {
  RIGHT_RAIL_OPEN_KEY,
  loadRightRailOpen,
  saveRightRailOpen,
  shouldHandleDrawerHotkey,
  type StorageLike,
};

export type BuiltinWidgetId = "lanes" | "radar" | "prs" | "voice" | "nextup";

export interface BuiltinWidgetEntry {
  id: BuiltinWidgetId;
  label: string;
  enabled: boolean;
  /** Pinned widgets stay in the top pinned section and are locked against drag. */
  pinned?: boolean;
}

export const DEFAULT_BUILTIN_WIDGETS: readonly BuiltinWidgetEntry[] = [
  { id: "lanes", label: "Fleet Telemetry", enabled: true },
  { id: "radar", label: "Live Radar", enabled: true },
  { id: "prs", label: "Open PRs & CI", enabled: true },
  { id: "voice", label: "Voice Dock", enabled: true },
  { id: "nextup", label: "Next Up", enabled: true },
];

const DEFAULT_BUILTIN_IDS = new Set<string>(
  DEFAULT_BUILTIN_WIDGETS.map((w) => w.id),
);

// Persistence helpers live in liveState.ts so App.tsx can keep the closed
// pull-tab lightweight without bundling RightRailDrawer on initial boot.

export function loadBuiltinWidgetConfig(
  storage?: StorageLike | null,
): BuiltinWidgetEntry[] {
  const defaults = DEFAULT_BUILTIN_WIDGETS.map((w) => ({ ...w }));
  if (!storage) return defaults;
  try {
    const raw = storage.getItem(RIGHT_RAIL_CONFIG_KEY);
    if (!raw) return defaults;
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return defaults;

    const validIds = new Set<string>(DEFAULT_BUILTIN_WIDGETS.map((d) => d.id));
    const seen = new Set<string>();
    const result: BuiltinWidgetEntry[] = [];

    for (const item of parsed) {
      if (!item || typeof item !== "object") continue;
      const obj = item as Record<string, unknown>;
      const id = typeof obj.id === "string" ? obj.id : "";
      if (!validIds.has(id) || seen.has(id)) continue;
      seen.add(id);
      const def = DEFAULT_BUILTIN_WIDGETS.find((d) => d.id === id)!;
      result.push({
        id: def.id,
        label: def.label,
        enabled: typeof obj.enabled === "boolean" ? obj.enabled : def.enabled,
        pinned: typeof obj.pinned === "boolean" ? obj.pinned : false,
      });
    }
    for (const def of DEFAULT_BUILTIN_WIDGETS) {
      if (!seen.has(def.id)) result.push({ ...def });
    }
    return result;
  } catch {
    return defaults;
  }
}

export function saveBuiltinWidgetConfig(
  storage: StorageLike | null | undefined,
  config: readonly BuiltinWidgetEntry[],
): void {
  if (!storage || typeof storage.setItem !== "function") return;
  try {
    storage.setItem(
      RIGHT_RAIL_CONFIG_KEY,
      JSON.stringify(
        config.map((c) => ({ id: c.id, enabled: c.enabled, pinned: c.pinned ?? false })),
      ),
    );
  } catch {
    // Ignore storage errors.
  }
}

export function toggleBuiltinWidget(
  config: readonly BuiltinWidgetEntry[],
  id: BuiltinWidgetId,
): BuiltinWidgetEntry[] {
  return config.map((item) =>
    item.id === id ? { ...item, enabled: !item.enabled } : item,
  );
}

export function setBuiltinWidgetPinned(
  config: readonly BuiltinWidgetEntry[],
  id: BuiltinWidgetId,
  pinned: boolean,
): BuiltinWidgetEntry[] {
  return config.map((item) =>
    item.id === id ? { ...item, pinned } : item,
  );
}

export function loadPinnedCustomWidgets(
  storage?: StorageLike | null,
): Set<string> {
  if (!storage) return new Set();
  try {
    const raw = storage.getItem(RIGHT_RAIL_PINNED_KEY);
    if (!raw) return new Set();
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return new Set();
    return new Set(parsed.filter((id): id is string => typeof id === "string"));
  } catch {
    return new Set();
  }
}

export function savePinnedCustomWidgets(
  storage: StorageLike | null | undefined,
  pinned: ReadonlySet<string>,
): void {
  if (!storage || typeof storage.setItem !== "function") return;
  try {
    storage.setItem(RIGHT_RAIL_PINNED_KEY, JSON.stringify([...pinned]));
  } catch {
    // Ignore storage errors.
  }
}

/**
 * Load the unified widget order (built-ins + custom ids). Corrupt or missing
 * storage falls back to `defaultIds` (built-ins in config order followed by
 * custom widgets sorted by position) so existing setups migrate cleanly.
 */
export function loadUnifiedWidgetOrder(
  storage: StorageLike | null | undefined,
  defaultIds: readonly string[],
): string[] {
  if (!storage) return [...defaultIds];
  try {
    const raw = storage.getItem(RIGHT_RAIL_ORDER_KEY);
    if (!raw) return [...defaultIds];
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [...defaultIds];
    return parsed.filter((id): id is string => typeof id === "string");
  } catch {
    return [...defaultIds];
  }
}

export function saveUnifiedWidgetOrder(
  storage: StorageLike | null | undefined,
  order: readonly string[],
): void {
  if (!storage || typeof storage.setItem !== "function") return;
  try {
    storage.setItem(RIGHT_RAIL_ORDER_KEY, JSON.stringify(order));
  } catch {
    // Ignore storage errors.
  }
}

/**
 * Reconcile a stored unified order with the currently known widget ids:
 * keep stored entries that still exist (in stored order), then append any
 * new ids in their default order. No duplicates, no drops.
 */
export function mergeWidgetOrder(
  stored: readonly string[],
  defaultIds: readonly string[],
): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const id of stored) {
    if (seen.has(id)) continue;
    seen.add(id);
    out.push(id);
  }
  for (const id of defaultIds) {
    if (seen.has(id)) continue;
    seen.add(id);
    out.push(id);
  }
  return out;
}


// reorderWidgetIds moves dragId relative to targetId within the unpinned
// entries (pinned widgets keep their top positions and are never reorder
// targets). `placement: "before"` (default, historical behavior) inserts the
// dragged id immediately before the target; `"after"` inserts it immediately
// after — which is what makes dragging a top widget to the bottom position
// (past the last card) work.
export function reorderWidgetIds(
  ids: readonly string[],
  dragId: string,
  targetId: string,
  placement: "before" | "after" = "before",
): string[] {
  if (dragId === targetId) return [...ids];
  const dragIdx = ids.indexOf(dragId);
  const targetIdx = ids.indexOf(targetId);
  if (dragIdx < 0 || targetIdx < 0) return [...ids];
  const copy = [...ids];
  const [moved] = copy.splice(dragIdx, 1);
  const targetIdxAfterRemoval = copy.indexOf(targetId);
  const insertAt =
    placement === "after" ? targetIdxAfterRemoval + 1 : targetIdxAfterRemoval;
  copy.splice(insertAt, 0, moved!);
  return copy;
}

export function moveBuiltinWidget(
  config: readonly BuiltinWidgetEntry[],
  id: BuiltinWidgetId,
  direction: "up" | "down",
): BuiltinWidgetEntry[] {
  const idx = config.findIndex((item) => item.id === id);
  if (idx < 0) return [...config];
  const nextIdx = direction === "up" ? idx - 1 : idx + 1;
  if (nextIdx < 0 || nextIdx >= config.length) return [...config];
  const copy = [...config];
  const [moved] = copy.splice(idx, 1);
  copy.splice(nextIdx, 0, moved!);
  return copy;
}

// moveCustomWidget / sortWidgetEntries remain exported for the Customize
// panel and legacy callers; render order itself is driven by the unified
// order (RIGHT_RAIL_ORDER_KEY).
export function sortWidgetEntries<T extends { id: string; pinned?: boolean }>(
  entries: readonly T[],
): T[] {
  return [...entries].sort((a, b) => {
    const ap = a.pinned ? 0 : 1;
    const bp = b.pinned ? 0 : 1;
    return ap - bp;
  });
}

export function moveCustomWidget(
  widgets: readonly RailWidget[],
  id: string,
  direction: "up" | "down",
): RailWidget[] {
  const sorted = [...widgets].sort((a, b) => a.position - b.position);
  const idx = sorted.findIndex((w) => w.id === id);
  if (idx < 0) return sorted;
  const nextIdx = direction === "up" ? idx - 1 : idx + 1;
  if (nextIdx < 0 || nextIdx >= sorted.length) return sorted;
  const copy = [...sorted];
  const [moved] = copy.splice(idx, 1);
  copy.splice(nextIdx, 0, moved!);
  return copy.map((w, i) => ({ ...w, position: i }));
}

// shouldHandleDrawerHotkey is re-exported from liveState.ts above.

function triggerBundleDownload(bundle: ExportedWidgetBundle, name: string): void {
  const slug =
    name
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "-")
      .replace(/^-+|-+$/g, "") || "widget";
  const blob = new Blob([JSON.stringify(bundle, null, 2)], {
    type: "application/json",
  });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = `${slug}.wb-widget.json`;
  document.body.appendChild(a);
  a.click();
  a.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export interface RightRailDrawerProps {
  open: boolean;
  onToggleOpen: () => void;  /** Link a PR on the selected thread (Custom Bar header); optional. */
  onLinkPull?: (url: string) => Promise<boolean>;

  threads: Record<string, Thread[]>;
  live: Record<string, ThreadLiveStatus | undefined>;
  tomtes: TomteRecord[];
  threadPulls: Record<string, ThreadPullsResponse | undefined>;
  scheduledTasks: Record<string, ScheduledTask[] | undefined>;
  userQuestions: Record<string, UserQuestion[] | undefined>;
  secretReqs: Record<string, SecretRequest[] | undefined>;
  selectedThreadId: string | null;
  highlightLaneId: string | null;
  laneRefreshKey: number;
  voice: string;
  voices: VoiceOption[];
  onChangeVoice: (nextVoice: string) => void;
  onSelectThread: (threadId: string) => void;
  onSelectTomte: (tomteId: string) => void;
  onSelectLaneOccupant: (occ: LaneOccupant) => void;
  onCapacityUpdate?: (data: LanesCapacityResponse) => void;
}

export function RightRailDrawer({
  open,
  onToggleOpen,
  onLinkPull,
  threads,
  live,
  tomtes,
  threadPulls,
  scheduledTasks,
  userQuestions,
  secretReqs,
  selectedThreadId,
  highlightLaneId,
  laneRefreshKey,
  voice,
  voices,
  onChangeVoice,
  onSelectThread,
  onSelectTomte,
  onSelectLaneOccupant,
  onCapacityUpdate,
}: RightRailDrawerProps) {
  const { status: voiceStatus } = useVoiceStatus();
  const [builtinConfig, setBuiltinConfig] = useState<BuiltinWidgetEntry[]>(() =>
    loadBuiltinWidgetConfig(
      typeof localStorage !== "undefined" ? localStorage : null,
    ),
  );
  const [customWidgets, setCustomWidgets] = useState<RailWidget[]>([]);
  const [pinnedCustomIds, setPinnedCustomIds] = useState<Set<string>>(() =>
    loadPinnedCustomWidgets(
      typeof localStorage !== "undefined" ? localStorage : null,
    ),
  );
  // Unified widget order (built-ins + custom ids) — the single source of
  // truth for render order and drag targets. Persisted to localStorage.
  const [unifiedOrder, setUnifiedOrder] = useState<string[]>(() =>
    mergeWidgetOrder(
      loadUnifiedWidgetOrder(
        typeof localStorage !== "undefined" ? localStorage : null,
        DEFAULT_BUILTIN_WIDGETS.map((w) => w.id),
      ),
      DEFAULT_BUILTIN_WIDGETS.map((w) => w.id),
    ),
  );
  // Ref mirror of the drag state so onDragOver/onDrop never read stale
  // closures and no state setter is ever invoked inside an updater.
  const dragIdRef = useRef<string | null>(null);
  const [dragState, setDragState] = useState<{
    dragId: string | null;
    overId: string | null;
    placement: "before" | "after";
  }>({ dragId: null, overId: null, placement: "before" });
  const [customizeOpen, setCustomizeOpen] = useState(false);
  const [linkPrOpen, setLinkPrOpen] = useState(false);
  const [linkPrUrl, setLinkPrUrl] = useState("");
  const [linkPrBusy, setLinkPrBusy] = useState(false);
  const [modalState, setModalState] = useState<{
    mode: "build" | "agent" | "import";
    editing: RailWidget | null;
  } | null>(null);
  const [latestLanes, setLatestLanes] = useState<LanesCapacityResponse | null>(
    null,
  );
  const [widgetsError, setWidgetsError] = useState<string | null>(null);

  useEffect(() => {
    saveBuiltinWidgetConfig(
      typeof localStorage !== "undefined" ? localStorage : null,
      builtinConfig,
    );
  }, [builtinConfig]);

  useEffect(() => {
    savePinnedCustomWidgets(
      typeof localStorage !== "undefined" ? localStorage : null,
      pinnedCustomIds,
    );
  }, [pinnedCustomIds]);

  // Persist the unified order (built-ins + custom ids) across reloads.
  useEffect(() => {
    saveUnifiedWidgetOrder(
      typeof localStorage !== "undefined" ? localStorage : null,
      unifiedOrder,
    );
  }, [unifiedOrder]);

  // Global `]` hotkey to pop out / collapse the right-hand drawer.
  useEffect(() => {
    const onKeyDown = (ev: KeyboardEvent): void => {
      if (shouldHandleDrawerHotkey(ev)) {
        ev.preventDefault();
        onToggleOpen();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [onToggleOpen]);

  const loadCustomWidgets = useCallback(async (signal?: AbortSignal) => {
    try {
      const res = await widgetsApi.listWidgets(signal);
      if (signal?.aborted) return;
      const list = [...(res.widgets ?? [])].sort(
        (a, b) => a.position - b.position,
      );
      setCustomWidgets(list);
      // Reconcile the unified order with the freshly loaded ids (keeps the
      // stored order for widgets that still exist, appends the new ones).
      setUnifiedOrder((prev) =>
        mergeWidgetOrder(prev, list.map((w) => w.id)),
      );
      setWidgetsError(null);
    } catch {
      // If backend widgets endpoint is not ready/offline, degrade quietly.
    }
  }, []);

  // Fetch custom widgets only while drawer is open (zero background tax when closed).
  useEffect(() => {
    if (!open) return;
    const ac = new AbortController();
    void loadCustomWidgets(ac.signal);
    return () => ac.abort();
  }, [open, loadCustomWidgets]);

  const knownThreadIds = useMemo(() => {
    const set = new Set<string>();
    for (const list of Object.values(threads)) {
      for (const t of list) set.add(t.id);
    }
    for (const tm of tomtes) {
      if (tm.thread_id) set.add(tm.thread_id);
    }
    return set;
  }, [threads, tomtes]);

  const bridgeSnapshot: WidgetBridgeSnapshot = useMemo(
    () => ({
      lanes: latestLanes,
      threads,
      live,
      tomtes,
      threadPulls,
      scheduledTasks,
      selectedThreadId,
      voiceStatus,
    }),
    [
      latestLanes,
      threads,
      live,
      tomtes,
      threadPulls,
      scheduledTasks,
      selectedThreadId,
      voiceStatus,
    ],
  );

  const handleCapacityUpdate = useCallback(
    (data: LanesCapacityResponse) => {
      setLatestLanes(data);
      onCapacityUpdate?.(data);
    },
    [onCapacityUpdate],
  );


  const handleSaveWidget = async (
    payload: CreateRailWidgetRequest,
    editingId: string | null,
  ): Promise<void> => {
    if (editingId) {
      const updated = await widgetsApi.updateWidget(editingId, payload);
      setCustomWidgets((prev) =>
        prev
          .map((w) => (w.id === editingId ? updated : w))
          .sort((a, b) => a.position - b.position),
      );
    } else {
      const created = await widgetsApi.createWidget({
        ...payload,
        enabled: true,
        position: customWidgets.length,
      });
      setCustomWidgets((prev) =>
        [...prev, created].sort((a, b) => a.position - b.position),
      );
    }
  };

  const handleImportWidget = async (
    bundle: ExportedWidgetBundle,
  ): Promise<void> => {
    const created = await widgetsApi.importWidget(bundle);
    setCustomWidgets((prev) =>
      [...prev, created].sort((a, b) => a.position - b.position),
    );
  };

  const handleToggleCustomWidget = async (widget: RailWidget): Promise<void> => {
    const nextEnabled = !widget.enabled;
    setCustomWidgets((prev) =>
      prev.map((w) =>
        w.id === widget.id ? { ...w, enabled: nextEnabled } : w,
      ),
    );
    try {
      await widgetsApi.updateWidget(widget.id, { enabled: nextEnabled });
    } catch (err) {
      setWidgetsError(err instanceof Error ? err.message : "Failed to update widget");
      void loadCustomWidgets();
    }
  };

  const handleDeleteCustomWidget = async (id: string): Promise<void> => {
    try {
      await widgetsApi.deleteWidget(id);
      setCustomWidgets((prev) => prev.filter((w) => w.id !== id));
    } catch (err) {
      setWidgetsError(err instanceof Error ? err.message : "Failed to delete widget");
    }
  };

  // A widget is pinned when its pin flag is set (built-ins in builtinConfig,
  // custom widgets in pinnedCustomIds).
  const isPinnedId = (id: string): boolean =>
    DEFAULT_BUILTIN_IDS.has(id as BuiltinWidgetId)
      ? builtinConfig.find((b) => b.id === id)?.pinned === true
      : pinnedCustomIds.has(id);

  // Move one widget one slot up/down within the UNIFIED order (built-ins +
  // custom together), keeping pinned widgets locked at the top. Used by the
  // Customize panel's up/down buttons so both lists stay consistent with drag.
  const moveWithinUnified = (id: string, dir: "up" | "down"): void => {
    if (isPinnedId(id)) return;
    setUnifiedOrder((prev) => {
      const idx = prev.indexOf(id);
      if (idx < 0) return prev;
      const targetIdx = dir === "up" ? idx - 1 : idx + 1;
      if (targetIdx < 0 || targetIdx >= prev.length) return prev;
      const neighbor = prev[targetIdx];
      if (neighbor === undefined || isPinnedId(neighbor)) return prev;
      return reorderWidgetIds(
        prev,
        id,
        neighbor,
        dir === "up" ? "before" : "after",
      );
    });
  };

  // --- pin & drag reorder -------------------------------------------------

  const handleToggleBuiltinPin = (id: BuiltinWidgetId): void => {
    setBuiltinConfig((prev) =>
      setBuiltinWidgetPinned(
        prev,
        id,
        !(prev.find((w) => w.id === id)?.pinned ?? false),
      ),
    );
  };

  const handleToggleCustomPin = (id: string): void => {
    setPinnedCustomIds((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
    // Pinning locks the widget in place: fold it to the front of the
    // configured (unpinned) order so pinned-first sort keeps it on top.
    setCustomWidgets((prev) => {
      const sorted = [...prev].sort((a, b) => a.position - b.position);
      const idx = sorted.findIndex((w) => w.id === id);
      if (idx < 0 || prev.find((w) => w.id === id)?.enabled === false) return prev;
      const [moved] = sorted.splice(idx, 1);
      sorted.splice(0, 0, moved!);
      const reordered = sorted.map((w, i) => ({ ...w, position: i }));
      void Promise.all(
        reordered.map((w) => widgetsApi.updateWidget(w.id, { position: w.position })),
      ).catch(() => {
        void loadCustomWidgets();
      });
      return reordered;
    });
  };

  /**
   * Unified reorder across built-ins + custom widgets: moves dragId before or
   * after targetId within the unified order, syncs `builtinConfig` relative
   * order and `customWidgets` positions, and persists both.
   */
  const applyUnifiedReorder = (
    dragId: string,
    targetId: string,
    placement: "before" | "after",
  ): void => {
    setUnifiedOrder((prev) => reorderWidgetIds(prev, dragId, targetId, placement));

    // Sync builtinConfig relative order from the unified order.
    setBuiltinConfig((prev) => {
      const idx = (id: string): number => {
        const i = unifiedOrder.indexOf(id);
        return i < 0 ? Number.MAX_SAFE_INTEGER : i;
      };
      return [...prev].sort((a, b) => idx(a.id) - idx(b.id));
    });

    // Sync customWidgets positions: only custom widgets that actually move
    // get persisted through widgetsApi.updateWidget.
    setCustomWidgets((prev) => {
      const sorted = [...prev].sort((a, b) => a.position - b.position);
      const pinned = sorted
        .filter((w) => pinnedCustomIds.has(w.id))
        .map((w) => w.id);
      const unpinned = sorted
        .filter((w) => !pinnedCustomIds.has(w.id))
        .map((w) => w.id);
      // The unified order may interleave built-ins; extract the custom-only
      // sequence and re-apply the same relative move.
      const customOnly = unifiedOrder.filter((id) => unpinned.includes(id));
      const nextUnpinned = reorderWidgetIds(customOnly, dragId, targetId, placement);
      const order = [...pinned, ...nextUnpinned];
      const before = new Map(sorted.map((w) => [w.id, w.position]));
      const reordered = order
        .map((id) => sorted.find((w) => w.id === id))
        .filter((w): w is RailWidget => w !== undefined)
        .map((w, i) => ({ ...w, position: i }));
      const changed = reordered.filter(
        (w) => before.get(w.id) !== w.position,
      );
      if (changed.length > 0) {
        void Promise.all(
          changed.map((w) => widgetsApi.updateWidget(w.id, { position: w.position })),
        ).catch(() => {
          void loadCustomWidgets();
        });
      }
      return reordered;
    });
  };

  const onWidgetDragStart = (
    ev: DragEvent<HTMLElement>,
    id: string,
    pinned: boolean,
  ) => {
    if (pinned) return; // pinned widgets are locked against dragging
    // Firefox & some browsers require explicit dataTransfer setup for the
    // drag to survive as a "move" operation.
    ev.dataTransfer.effectAllowed = "move";
    ev.dataTransfer.setData("text/plain", id);
    dragIdRef.current = id;
    setDragState({ dragId: id, overId: null, placement: "before" });
  };

  const onWidgetDragOver = (
    ev: DragEvent<HTMLElement>,
    id: string,
  ) => {
    const dragId = dragIdRef.current;
    if (!dragId || dragId === id) return;
    ev.preventDefault();
    ev.dataTransfer.dropEffect = "move";
    // Pointer placement relative to the card's vertical midpoint decides
    // whether the dragged card lands before or after this target.
    const rect = ev.currentTarget.getBoundingClientRect();
    const placement: "before" | "after" =
      ev.clientY >= rect.top + rect.height / 2 ? "after" : "before";
    setDragState((prev) =>
      prev.dragId && prev.dragId !== id
        ? { dragId: prev.dragId, overId: id, placement }
        : prev,
    );
  };

  const onWidgetDrop = (ev: DragEvent<HTMLElement>, id: string) => {
    const dragId = dragIdRef.current;
    if (!dragId || dragId === id) return;
    ev.preventDefault();
    // Read placement from the last dragOver for this target (state may lag);
    // recompute from the pointer position for the final, exact decision.
    const rect = ev.currentTarget.getBoundingClientRect();
    const placement: "before" | "after" =
      ev.clientY >= rect.top + rect.height / 2 ? "after" : "before";
    dragIdRef.current = null;
    setDragState({ dragId: null, overId: null, placement: "before" });
    applyUnifiedReorder(dragId, id, placement);
  };

  const onWidgetDragEnd = () => {
    dragIdRef.current = null;
    setDragState({ dragId: null, overId: null, placement: "before" });
  };

  const wrapWidgetCard = (
    key: string,
    id: string,
    pinned: boolean,
    card: ReactNode,
  ): ReactElement => {
    const dragClasses = [
      "rr-card",
      pinned ? "is-pinned" : "",
      dragState.dragId === id ? "is-dragging" : "",
      dragState.overId === id && dragState.dragId !== null
        ? dragState.placement === "after"
          ? "is-drop-after"
          : "is-drop-before"
        : "",
    ]
      .filter(Boolean)
      .join(" ");
    return (
      <div
        key={key}
        className={dragClasses}
        data-widget-card={id}
        data-widget-pinned={pinned ? "true" : "false"}
        draggable={!pinned}
        onDragStart={(ev) => onWidgetDragStart(ev, id, pinned)}
        onDragOver={(ev) => {
          if (!pinned) onWidgetDragOver(ev, id);
        }}
        onDrop={(ev) => {
          if (!pinned) onWidgetDrop(ev, id);
        }}
        onDragEnd={onWidgetDragEnd}
      >
        <div className="rr-card-bar">
          <span
            className="rr-card-grip"
            data-widget-drag-handle={id}
            title={pinned ? "Unpin to drag" : "Drag to reorder"}
            aria-hidden
          >
            ⠿
          </span>
          <button
            type="button"
            className="rr-card-pin"
            data-widget-pin={id}
            aria-pressed={pinned}
            title={pinned ? "Unpin widget" : "Pin widget to top"}
            onClick={() =>
              DEFAULT_BUILTIN_IDS.has(id as BuiltinWidgetId)
                ? handleToggleBuiltinPin(id as BuiltinWidgetId)
                : handleToggleCustomPin(id)
            }
          >
            {pinned ? "⊘" : "◈"}
          </button>
        </div>
        {card}
      </div>
    );
  };

  const handleExportCustomWidget = async (widget: RailWidget): Promise<void> => {
    try {
      const bundle = await widgetsApi.exportWidget(widget.id);
      triggerBundleDownload(bundle, widget.name);
    } catch {
      triggerBundleDownload(buildWidgetExportJson(widget), widget.name);
    }
  };

  // Collapsed state: zero width in layout, only a subtle non-intrusive edge pull-tab.
  if (!open) {
    return (
      <button
        type="button"
        className="rr-edge-tab"
        data-right-rail-toggle
        aria-expanded={false}
        aria-label="Open Custom Bar"
        title="Open Custom Bar (])"
        onClick={onToggleOpen}
      >
        <span className="rr-edge-tab-grip" aria-hidden="true" />
      </button>
    );
  }

  const builtinEnabled = builtinConfig.filter((b) => b.enabled);
  const customEnabled = customWidgets
    .filter((w) => w.enabled)
    .map((w) => ({
      ...w,
      pinned: pinnedCustomIds.has(w.id),
    }));
  // Unified render order: all enabled built-ins + custom widgets in ONE list,
  // ordered by the persisted unified order (defaults: builtinConfig order
  // followed by custom widgets sorted by position). Pinned widgets stay
  // locked at the top, preserving their unified order among themselves.
  const enabledIds = mergeWidgetOrder(
    unifiedOrder,
    [
      ...builtinEnabled.map((b) => b.id),
      ...customEnabled.map((w) => w.id),
    ],
  );
  const orderedEntries: Array<
    | { kind: "builtin"; id: BuiltinWidgetId; pinned: boolean }
    | { kind: "custom"; id: string; pinned: boolean }
  > = [];
  {
    const builtinById = new Map(builtinEnabled.map((b) => [b.id, b]));
    const customById = new Map(customEnabled.map((w) => [w.id, w]));
    for (const id of enabledIds) {
      const b = DEFAULT_BUILTIN_IDS.has(id as BuiltinWidgetId)
        ? builtinById.get(id as BuiltinWidgetId)
        : undefined;
      if (b !== undefined) {
        orderedEntries.push({
          kind: "builtin",
          id: id as BuiltinWidgetId,
          pinned: b.pinned === true,
        });
        continue;
      }
      const w = customById.get(id);
      if (w !== undefined) {
        orderedEntries.push({ kind: "custom", id, pinned: w.pinned });
      }
    }
    orderedEntries.sort((a, b) => Number(b.pinned) - Number(a.pinned)); // stable: pinned first
  }
  const enabledWidgetCount = orderedEntries.length;

  const renderBuiltin = (id: BuiltinWidgetId) => {
    switch (id) {
      case "lanes":
        return (
          <LaneTelemetryWidget
            key="lanes"
            active={open}
            refreshKey={laneRefreshKey}
            highlightLaneId={highlightLaneId}
            onCapacityUpdate={handleCapacityUpdate}
            onSelectOccupant={onSelectLaneOccupant}
          />
        );
      case "radar":
        return (
          <LiveRadarWidget
            key="radar"
            threads={threads}
            live={live}
            tomtes={tomtes}
            userQuestions={userQuestions}
            secretReqs={secretReqs}
            onSelectThread={onSelectThread}
            onSelectTomte={onSelectTomte}
          />
        );
      case "prs":
        return (
          <OpenPrsWidget
            key="prs"
            threadPulls={threadPulls}
            onSelectThread={onSelectThread}
          />
        );
      case "voice":
        return (
          <CompactVoiceDockWidget
            key="voice"
            active={open}
            voice={voice}
            voices={voices}
            onChangeVoice={onChangeVoice}
          />
        );
      case "nextup":
        return (
          <NextUpWidget
            key="nextup"
            active={open}
            selectedThreadId={selectedThreadId}
            scheduledTasks={scheduledTasks}
            tomtes={tomtes}
            onSelectThread={onSelectThread}
            onSelectTomte={onSelectTomte}
          />
        );
    }
  };

  return (
    <>
      <aside
        className="rr-drawer"
        data-right-rail
        data-right-rail-open="true"
        aria-label="Custom Bar"
      >
        <header className="rr-header">
          <div className="rr-header-title">
            <span data-right-rail-title>Custom Bar</span>
            <kbd className="rr-hotkey-kbd" title="Toggle with ]">
              ]
            </kbd>
          </div>
          <div className="rr-header-actions">
            <button
              type="button"
              className={"icon-btn rr-hdr-btn" + (linkPrOpen ? " is-active" : "")}
              data-right-rail-link-pr
              aria-expanded={linkPrOpen}
              aria-pressed={linkPrOpen}
              title="Link or watch a pull request on this thread"
              onClick={() => setLinkPrOpen((o) => !o)}
            >
              <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden>
                <circle cx="4" cy="4" r="2" stroke="currentColor" strokeWidth="1.5" />
                <circle cx="4" cy="12" r="2" stroke="currentColor" strokeWidth="1.5" />
                <circle cx="12" cy="8" r="2" stroke="currentColor" strokeWidth="1.5" />
                <path d="M4 6v4M6 4h2a2 2 0 0 1 2 2v0M10.5 9.5 8 12H6" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
              </svg>
            </button>
            <button
              type="button"
              className={"icon-btn rr-hdr-btn" + (customizeOpen ? " is-active" : "")}
              data-right-rail-customize
              aria-expanded={customizeOpen}
              title="Customize widgets"
              onClick={() => setCustomizeOpen((c) => !c)}
            >
              <SlidersIcon />
            </button>
            <button
              type="button"
              className="icon-btn rr-hdr-btn"
              data-right-rail-close
              aria-label="Close Custom Bar"
              title="Close Custom Bar (])"
              onClick={onToggleOpen}
            >
              ›
            </button>
          </div>
        </header>

        {customizeOpen && (
          <div className="rr-customize" data-right-rail-customize-panel>
            <div className="rr-cust-section">
              <div className="rr-cust-label">Built-in Widgets</div>
              {builtinConfig.map((item, idx) => (
                <div key={item.id} className="rr-cust-row">
                  <label className="rr-cust-check">
                    <input
                      type="checkbox"
                      checked={item.enabled}
                      data-cust-toggle={item.id}
                      onChange={() =>
                        setBuiltinConfig((prev) =>
                          toggleBuiltinWidget(prev, item.id),
                        )
                      }
                    />
                    <span>{item.label}</span>
                  </label>
                  <span className="rr-cust-arrows">
                    <button
                      type="button"
                      className="rr-mini-btn"
                      aria-label={`Move ${item.label} up`}
                      disabled={idx === 0}
                        onClick={() => {
                          setBuiltinConfig((prev) =>
                            moveBuiltinWidget(prev, item.id, "up"),
                          );
                          moveWithinUnified(item.id, "up");
                        }}
                    >
                      ↑
                    </button>
                    <button
                      type="button"
                      className="rr-mini-btn"
                      aria-label={`Move ${item.label} down`}
                      disabled={idx === builtinConfig.length - 1}
                      onClick={() => {
                        setBuiltinConfig((prev) =>
                          moveBuiltinWidget(prev, item.id, "down"),
                        );
                        moveWithinUnified(item.id, "down");
                      }}
                    >
                      ↓
                    </button>
                  </span>
                </div>
              ))}
            </div>

            <div className="rr-cust-section">
              <div className="rr-cust-label">Custom Widgets</div>
              {customWidgets.length === 0 ? (
                <div className="rr-empty">No custom widgets installed</div>
              ) : (
                customWidgets.map((w, idx) => (
                  <div key={w.id} className="rr-cust-row">
                    <label className="rr-cust-check">
                      <input
                        type="checkbox"
                        checked={w.enabled}
                        onChange={() => void handleToggleCustomWidget(w)}
                      />
                      <span title={w.description}>{w.name}</span>
                    </label>
                    <span className="rr-cust-arrows">
                      <button
                        type="button"
                        className="rr-mini-btn"
                        aria-label={`Move ${w.name} up`}
                        disabled={idx === 0}
                        onClick={() => moveWithinUnified(w.id, "up")}
                      >
                        ↑
                      </button>
                      <button
                        type="button"
                        className="rr-mini-btn"
                        aria-label={`Move ${w.name} down`}
                        disabled={idx === customWidgets.length - 1}
                        onClick={() => moveWithinUnified(w.id, "down")}
                      >
                        ↓
                      </button>
                      <button
                        type="button"
                        className="rr-mini-btn"
                        title="Export JSON"
                        onClick={() => void handleExportCustomWidget(w)}
                      >
                        Exp
                      </button>
                    </span>
                  </div>
                ))
              )}

              <div className="rr-cust-cta-row">
                <button
                  type="button"
                  className="rr-cta-btn"
                  data-widget-new-btn
                  onClick={() => setModalState({ mode: "build", editing: null })}
                >
                  + New Widget
                </button>
                <button
                  type="button"
                  className="rr-cta-btn rr-cta-accent"
                  data-widget-agent-btn
                  onClick={() => setModalState({ mode: "agent", editing: null })}
                >
                  Create with Agent
                </button>
                <button
                  type="button"
                  className="rr-cta-btn"
                  data-widget-import-btn
                  onClick={() => setModalState({ mode: "import", editing: null })}
                >
                  Import JSON
                </button>
              </div>
            </div>

            {widgetsError && <div className="rr-inline-err">{widgetsError}</div>}
          </div>
        )}

        {linkPrOpen && (
          <form
            className="pr-link-form"
            data-pr-link-form
            onSubmit={(ev) => {
              ev.preventDefault();
              const trimmed = linkPrUrl.trim();
              if (!trimmed || !onLinkPull) return;
              setLinkPrBusy(true);
              void onLinkPull(trimmed).then((ok) => {
                setLinkPrBusy(false);
                if (ok) {
                  setLinkPrUrl("");
                  setLinkPrOpen(false);
                }
              });
            }}
          >
            <input
              type="url"
              className="input pr-link-input"
              data-pr-link-input
              value={linkPrUrl}
              onChange={(ev) => setLinkPrUrl(ev.target.value)}
              placeholder="Paste pull request URL (e.g. https://git.example/org/repo/pulls/42)"
              disabled={linkPrBusy}
              autoFocus
            />
            <button
              type="submit"
              className="btn btn-primary"
              disabled={linkPrBusy || linkPrUrl.trim() === ""}
            >
              {linkPrBusy ? "Linking…" : "Link PR"}
            </button>
          </form>
        )}

        <div className="rr-body" data-right-rail-body>
          {enabledWidgetCount === 0 ? (
            <div className="rr-empty">
              All widgets hidden — open Customize above to enable widgets.
            </div>
          ) : (
            orderedEntries.map((entry) =>
              entry.kind === "builtin"
                ? wrapWidgetCard(
                    entry.id,
                    entry.id,
                    entry.pinned,
                    renderBuiltin(entry.id),
                  )
                : wrapWidgetCard(
                    entry.id,
                    entry.id,
                    entry.pinned,
                    <CustomWidgetHost
                      widget={customEnabled.find((w) => w.id === entry.id)!}
                      snapshot={bridgeSnapshot}
                      knownThreadIds={knownThreadIds}
                      onNavigateThread={onSelectThread}
                      onEdit={(target) =>
                        setModalState({ mode: "build", editing: target })
                      }
                      onDelete={handleDeleteCustomWidget}
                      onExport={handleExportCustomWidget}
                    />,
                  ),
            )
          )}
        </div>
      </aside>

      {modalState && (
        <WidgetBuilderModal
          initialWidget={modalState.editing}
          initialMode={modalState.mode}
          onClose={() => setModalState(null)}
          onSave={handleSaveWidget}
          onImport={handleImportWidget}
        />
      )}
    </>
  );
}
