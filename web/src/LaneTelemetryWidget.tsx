// LaneTelemetryWidget — precision hardware/telemetry instrument card for the
// Right-Hand Pop-Out Sidebar (Track U2).
//
// Displays:
//   - Compact fleet summary strip inside the widget (NOT in the top app bar):
//     e.g. `LOCAL FLEET · 5/12 SLOTS · 242 tok/s`
//   - Per-lane instrument cards with live status pulse, 60-point inline SVG
//     tok/s sparkline, tabular-nums TPS (or dim `last 245 t/s` when idle),
//     hardware spec pill (GPU model · °C · W · VRAM), KV/MTP cache pills
//   - Per-sub-lane slot matrix (S0, S1, S2, S3) with state badge, context fill
//     micro-bar (held_tokens / window_tokens), and clickable occupant label.
//
// Polling runs every 2.5s ONLY while `active` (RH drawer open) and the tab is
// visible — zero background polling tax when collapsed. Degrades gracefully
// when `telemetry` is absent by synthesizing the slot matrix from
// `max_slots` and `occupants`.

import { useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import { isAbortError } from "./api";
import { CpuIcon } from "./appIcons";
import { laneSeverity, normalizeLaneKey } from "./laneCapacityState";
import {
  fetchLanesCapacity,
  type LaneCapacityEntryWithTelemetry,
  type LaneOccupant,
  type LanesCapacityResponse,
  type SubLaneTelemetry,
} from "./widgetsApi";

/** Poll cadence while the Right-Hand Drawer is open and tab is visible. */
export const TELEMETRY_POLL_MS = 2_500;
export const SPARKLINE_MAX_POINTS = 60;

export type LaneLiveVisualState =
  | "down"
  | "overbooked"
  | "decode"
  | "prefill"
  | "busy"
  | "idle";

export interface SparklineGeometry {
  linePath: string;
  areaPath: string;
  lastX: number;
  lastY: number;
  peak: number;
  latest: number;
  count: number;
}

export interface FleetTelemetrySummary {
  usedSlots: number;
  maxSlots: number;
  fleetTokS: number;
  activeLanes: number;
  totalLanes: number;
  hasOverbooked: boolean;
  hasFull: boolean;
  anyDecoding: boolean;
}

/**
 * Pure SVG sparkline path builder for up to 60 tok/s samples.
 * Never returns NaN; produces a flat baseline when all samples are zero or empty.
 */
export function buildSparklineGeometry(
  history: readonly number[] | undefined,
  width = 84,
  height = 20,
): SparklineGeometry {
  const clean = (history ?? [])
    .filter((v) => typeof v === "number" && Number.isFinite(v) && v >= 0)
    .slice(-SPARKLINE_MAX_POINTS);

  const padY = 2;
  const usableH = Math.max(1, height - padY * 2);
  const baseY = height - padY;

  if (clean.length === 0) {
    const linePath = `M 0 ${baseY.toFixed(1)} L ${width.toFixed(1)} ${baseY.toFixed(1)}`;
    const areaPath = `${linePath} L ${width.toFixed(1)} ${height} L 0 ${height} Z`;
    return {
      linePath,
      areaPath,
      lastX: width,
      lastY: baseY,
      peak: 0,
      latest: 0,
      count: 0,
    };
  }

  const pts = clean.length === 1 ? [clean[0]!, clean[0]!] : clean;
  const peak = Math.max(1, ...pts);
  const stepX = width / Math.max(1, pts.length - 1);

  const coords = pts.map((val, idx) => {
    const x = idx * stepX;
    const norm = Math.min(1, Math.max(0, val / peak));
    const y = baseY - norm * usableH;
    return { x, y };
  });

  const linePath = coords
    .map((pt, i) => `${i === 0 ? "M" : "L"} ${pt.x.toFixed(1)} ${pt.y.toFixed(1)}`)
    .join(" ");
  const last = coords[coords.length - 1]!;
  const areaPath = `${linePath} L ${last.x.toFixed(1)} ${height} L 0 ${height} Z`;

  return {
    linePath,
    areaPath,
    lastX: last.x,
    lastY: last.y,
    peak: Math.max(...clean),
    latest: clean[clean.length - 1]!,
    count: clean.length,
  };
}

/** Format token counts compactly for sub-lane context bars (e.g. `12.4k`). */
export function formatTokenCount(tokens: number): string {
  if (!Number.isFinite(tokens) || tokens <= 0) return "0";
  if (tokens < 1_000) return `${Math.round(tokens)}`;
  if (tokens < 100_000) {
    const k = tokens / 1_000;
    return `${k >= 10 ? k.toFixed(0) : k.toFixed(1)}k`;
  }
  return `${Math.round(tokens / 1_000)}k`;
}

/**
 * Resolve the visual state of one lane from capacity + optional telemetry.
 */
export function resolveLaneLiveState(
  lane: LaneCapacityEntryWithTelemetry,
): LaneLiveVisualState {
  if (lane.state !== "up") {
    return "down";
  }
  if (lane.telemetry?.reachable === false && Boolean(lane.telemetry?.engine_kind)) {
    return "down";
  }
  if (lane.overbooked || lane.used_slots > lane.max_slots) {
    return "overbooked";
  }
  const telState = lane.telemetry?.live_state?.toLowerCase();
  if (telState === "decode") return "decode";
  if (telState === "prefill") return "prefill";
  const sublanes = lane.telemetry?.sublanes ?? [];
  if (sublanes.some((s) => s.state?.toLowerCase() === "decode")) return "decode";
  if (sublanes.some((s) => s.state?.toLowerCase() === "prefill")) return "prefill";
  if (
    telState === "processing" ||
    sublanes.some((s) => s.state?.toLowerCase() === "processing") ||
    lane.used_slots > 0 ||
    (lane.telemetry?.tok_s ?? 0) > 0
  ) {
    return "busy";
  }
  return "idle";
}

/**
 * Build the per-sub-lane slot list (`S0`..`Sn`). Uses `lane.telemetry.sublanes`
 * when present, and degrades gracefully from `max_slots` + `occupants` when
 * telemetry is absent.
 */
export function buildSubLaneSlots(
  lane: LaneCapacityEntryWithTelemetry,
): SubLaneTelemetry[] {
  const telSublanes = lane.telemetry?.sublanes;
  if (Array.isArray(telSublanes) && telSublanes.length > 0) {
    const hasPairedOccupant = telSublanes.some((s) => Boolean(s.occupant));
    return [...telSublanes]
      .sort((a, b) => a.slot - b.slot)
      .map((s) => ({
        ...s,
        held_tokens: Number.isFinite(s.held_tokens) ? Math.max(0, s.held_tokens) : 0,
        window_tokens: Number.isFinite(s.window_tokens)
          ? Math.max(0, s.window_tokens)
          : (lane.window_per_slot ?? 0),
        occupant: s.occupant ?? (hasPairedOccupant ? null : (lane.occupants[s.slot] ?? null)),
      }));
  }

  const total = Math.max(lane.max_slots, lane.used_slots, lane.occupants.length);
  const windowTokens = lane.window_per_slot ?? 0;
  const slots: SubLaneTelemetry[] = [];
  for (let i = 0; i < total; i += 1) {
    const occ = lane.occupants[i] ?? null;
    const isOccupied = occ !== null || i < lane.used_slots;
    const state =
      lane.state !== "up"
        ? "down"
        : isOccupied
          ? "busy"
          : "idle";
    slots.push({
      slot: i,
      state,
      held_tokens: 0,
      window_tokens: windowTokens,
      occupant: occ
        ? {
            thread_id: occ.thread_id,
            title: occ.title,
            kind: occ.kind,
            tomte_id: occ.tomte_id,
            tomte_name: occ.tomte_name,
            session_id: occ.session_id,
            model: occ.model,
          }
        : null,
    });
  }
  return slots;
}

/**
 * Format compact hardware telemetry pill:
 * e.g. `3090 · 44°C · 31W · 23.9/24G` or fallback `3090 · host`.
 */
export function formatHardwareSpec(lane: LaneCapacityEntryWithTelemetry): string {
  const parts: string[] = [];
  const card = lane.card?.trim();
  if (card) parts.push(card);

  const tel = lane.telemetry;
  if (tel) {
    if (typeof tel.gpu_temp_c === "number" && Number.isFinite(tel.gpu_temp_c)) {
      parts.push(`${Math.round(tel.gpu_temp_c)}°C`);
    }
    if (typeof tel.gpu_power_w === "number" && Number.isFinite(tel.gpu_power_w)) {
      parts.push(`${Math.round(tel.gpu_power_w)}W`);
    }
    if (
      typeof tel.gpu_mem_used_mib === "number" &&
      typeof tel.gpu_mem_total_mib === "number" &&
      Number.isFinite(tel.gpu_mem_used_mib) &&
      Number.isFinite(tel.gpu_mem_total_mib) &&
      tel.gpu_mem_total_mib > 0
    ) {
      const usedG = tel.gpu_mem_used_mib / 1024;
      const totalG = tel.gpu_mem_total_mib / 1024;
      const usedStr = usedG >= 10 ? usedG.toFixed(1) : usedG.toFixed(1);
      const totalStr = Number.isInteger(totalG)
        ? String(totalG)
        : totalG.toFixed(0);
      parts.push(`${usedStr}/${totalStr}G`);
    } else if (
      typeof tel.gpu_util_pct === "number" &&
      Number.isFinite(tel.gpu_util_pct)
    ) {
      parts.push(`${Math.round(tel.gpu_util_pct)}% GPU`);
    }
  } else if (lane.host?.trim()) {
    parts.push(lane.host.trim());
  }

  return parts.join(" · ");
}

/** Compute fleet-wide rollup metrics for the widget summary strip. */
export function computeFleetSummary(
  data: LanesCapacityResponse | null,
): FleetTelemetrySummary {
  const lanes = data?.lanes ?? [];
  const usedSlots =
    data?.total_used ?? lanes.reduce((sum, l) => sum + l.used_slots, 0);
  const maxSlots =
    data?.total_max ?? lanes.reduce((sum, l) => sum + l.max_slots, 0);
  const computedTokS = lanes.reduce((sum, l) => {
    if (l.state !== "up" || l.telemetry?.reachable === false) return sum;
    const t = l.telemetry?.tok_s;
    return sum + (typeof t === "number" && Number.isFinite(t) && t > 0 ? t : 0);
  }, 0);
  const fleetTokS =
    typeof data?.fleet_tok_s === "number" && Number.isFinite(data.fleet_tok_s)
      ? Math.max(0, data.fleet_tok_s)
      : computedTokS;
  const activeLanes = lanes.filter(
    (l) => l.state === "up" && l.used_slots > 0,
  ).length;
  const hasOverbooked = lanes.some((l) => laneSeverity(l) === "overbooked");
  const hasFull = lanes.some((l) => laneSeverity(l) === "full");
  const anyDecoding = lanes.some((l) => {
    const st = resolveLaneLiveState(l);
    return st === "decode" || st === "prefill" || (l.telemetry?.tok_s ?? 0) > 0;
  });

  return {
    usedSlots,
    maxSlots,
    fleetTokS,
    activeLanes,
    totalLanes: lanes.length,
    hasOverbooked,
    hasFull,
    anyDecoding,
  };
}

// -----------------------------------------------------------------------------
// Active-only Poller Controller (zero polling tax when collapsed)
// -----------------------------------------------------------------------------

export interface TelemetryPollerOptions {
  intervalMs?: number;
  onTick: () => void;
  isVisible?: () => boolean;
  setIntervalFn?: (fn: () => void, ms: number) => number;
  clearIntervalFn?: (id: number) => void;
}

export interface TelemetryPoller {
  setActive: (active: boolean) => void;
  handleVisibilityChange: () => void;
  dispose: () => void;
  isRunning: () => boolean;
}

/**
 * Pure DOM-injectable poller controller: starts a 2.5s interval ONLY while
 * `active` is true; stops immediately when `active` becomes false or disposed.
 */
export function createTelemetryPoller(
  opts: TelemetryPollerOptions,
): TelemetryPoller {
  const intervalMs = opts.intervalMs ?? TELEMETRY_POLL_MS;
  const isVisible =
    opts.isVisible ??
    (() =>
      typeof document === "undefined"
        ? true
        : document.visibilityState === "visible");
  const setIntervalFn =
    opts.setIntervalFn ?? ((fn, ms) => window.setInterval(fn, ms));
  const clearIntervalFn =
    opts.clearIntervalFn ?? ((id) => window.clearInterval(id));

  let active = false;
  let timerId: number | null = null;

  const stop = (): void => {
    if (timerId !== null) {
      clearIntervalFn(timerId);
      timerId = null;
    }
  };

  const start = (): void => {
    if (timerId !== null) return;
    timerId = setIntervalFn(() => {
      if (active && isVisible()) {
        opts.onTick();
      }
    }, intervalMs);
  };

  return {
    setActive(next: boolean): void {
      if (next === active) return;
      active = next;
      if (active) {
        if (isVisible()) opts.onTick();
        start();
      } else {
        stop();
      }
    },
    handleVisibilityChange(): void {
      if (active && isVisible()) {
        opts.onTick();
      }
    },
    dispose(): void {
      active = false;
      stop();
    },
    isRunning(): boolean {
      return timerId !== null;
    },
  };
}

// -----------------------------------------------------------------------------
// Component
// -----------------------------------------------------------------------------

export interface LaneTelemetryWidgetProps {
  /** Polls every 2.5s ONLY when true (drawer open). */
  active: boolean;
  refreshKey?: number;
  highlightLaneId?: string | null;
  initialData?: LanesCapacityResponse | null;
  initialError?: string | null;
  onCapacityUpdate?: (data: LanesCapacityResponse) => void;
  onSelectOccupant?: (occ: LaneOccupant) => void;
}

const SLOT_STATE_LABEL: Record<string, string> = {
  decode: "DECODE",
  prefill: "PREFILL",
  busy: "BUSY",
  idle: "FREE",
  down: "OFF",
};

export function LaneTelemetryWidget({
  active,
  refreshKey = 0,
  highlightLaneId = null,
  initialData = null,
  initialError = null,
  onCapacityUpdate,
  onSelectOccupant,
}: LaneTelemetryWidgetProps) {
  const [data, setData] = useState<LanesCapacityResponse | null>(initialData);
  const [error, setError] = useState<string | null>(initialError);
  const [collapsedLanes, setCollapsedLanes] = useState<Set<string>>(
    () => new Set(),
  );
  const gradPrefix = useId().replace(/:/g, "");

  const reqEpoch = useRef(0);
  const abortRef = useRef<AbortController | null>(null);
  const onCapacityUpdateRef = useRef(onCapacityUpdate);
  onCapacityUpdateRef.current = onCapacityUpdate;

  const refresh = useCallback(async () => {
    abortRef.current?.abort();
    const ac = new AbortController();
    abortRef.current = ac;
    const epoch = ++reqEpoch.current;
    try {
      const resp = await fetchLanesCapacity(ac.signal);
      if (epoch !== reqEpoch.current) return;
      setData(resp);
      setError(null);
      onCapacityUpdateRef.current?.(resp);
    } catch (err) {
      if (epoch !== reqEpoch.current || isAbortError(err)) return;
      // Surface a crisp error state when no snapshot has loaded yet; when a
      // snapshot is already visible, keep last known telemetry across blips.
      const msg =
        err instanceof Error && err.message.trim()
          ? err.message.trim()
          : "Unable to load fleet telemetry";
      setError(msg);
    }
  }, []);

  useEffect(() => {
    if (!active) {
      reqEpoch.current += 1;
      abortRef.current?.abort();
      abortRef.current = null;
      return;
    }
    const poller = createTelemetryPoller({
      intervalMs: TELEMETRY_POLL_MS,
      onTick: () => {
        void refresh();
      },
    });
    poller.setActive(true);
    const onVis = () => poller.handleVisibilityChange();
    document.addEventListener("visibilitychange", onVis);
    return () => {
      document.removeEventListener("visibilitychange", onVis);
      poller.dispose();
      reqEpoch.current += 1;
      abortRef.current?.abort();
      abortRef.current = null;
    };
  }, [active, refresh]);

  useEffect(() => {
    if (active && refreshKey > 0) {
      void refresh();
    }
  }, [active, refreshKey, refresh]);

  const summary = useMemo(() => computeFleetSummary(data), [data]);
  const lanes = data?.lanes ?? [];
  const highlightKey = highlightLaneId ? normalizeLaneKey(highlightLaneId) : null;

  const toggleLaneFold = (laneId: string): void => {
    setCollapsedLanes((prev) => {
      const next = new Set(prev);
      if (next.has(laneId)) next.delete(laneId);
      else next.add(laneId);
      return next;
    });
  };

  const summaryTone = summary.hasOverbooked
    ? "crit"
    : summary.hasFull
      ? "warn"
      : summary.anyDecoding
        ? "live"
        : "idle";

  return (
    <section
      className="rr-widget ltw-card"
      data-rail-widget="lanes"
      data-ltw
      aria-label="Fleet telemetry"
    >
      <div className="ltw-summary-strip" data-ltw-summary>
        <span className="ltw-summary-brand">
          <CpuIcon size={13} />
          <span className="ltw-summary-label">LOCAL FLEET</span>
        </span>
        <span className="ltw-summary-sep" aria-hidden="true">
          ·
        </span>
        <span
          className={`ltw-summary-slots ltw-tone-${summaryTone}`}
          data-ltw-slots-pill
        >
          {summary.usedSlots}/{summary.maxSlots} SLOTS
        </span>
        <span className="ltw-summary-sep" aria-hidden="true">
          ·
        </span>
        <span
          className={
            "ltw-summary-tps" +
            (summary.fleetTokS > 0 ? " is-live" : "")
          }
          data-ltw-fleet-tps
        >
          {Math.round(summary.fleetTokS)} tok/s
        </span>
      </div>

      {data === null ? (
        error ? (
          <div className="ltw-empty ltw-error" role="alert" data-ltw-error>
            <span className="ltw-error-text">
              Fleet telemetry unavailable: {error}
            </span>
            <button
              type="button"
              className="ltw-retry-btn"
              onClick={() => void refresh()}
            >
              Retry
            </button>
          </div>
        ) : (
          <div className="ltw-empty">Connecting to fleet telemetry…</div>
        )
      ) : lanes.length === 0 ? (
        <div className="ltw-empty">No inference lanes configured</div>
      ) : (
        <div className="ltw-lanes">
          {lanes.map((lane) => {
            const visualState = resolveLaneLiveState(lane);
            const tel = lane.telemetry;
            const slots = buildSubLaneSlots(lane);
            const hwSpec = formatHardwareSpec(lane);
            const spark = buildSparklineGeometry(tel?.tok_s_history, 82, 18);
            const isHighlighted =
              highlightKey !== null && normalizeLaneKey(lane.id) === highlightKey;
            const isFolded = collapsedLanes.has(lane.id);
            const gradId = `${gradPrefix}-spark-${lane.id.replace(/[^a-zA-Z0-9_-]/g, "")}`;

            const liveTokS =
              typeof tel?.tok_s === "number" && Number.isFinite(tel.tok_s)
                ? tel.tok_s
                : 0;
            const lastTokS =
              typeof tel?.last_tok_s === "number" && Number.isFinite(tel.last_tok_s)
                ? tel.last_tok_s
                : 0;
            const meanTokS =
              typeof tel?.tok_s_mean === "number" && Number.isFinite(tel.tok_s_mean)
                ? tel.tok_s_mean
                : 0;

            return (
              <div
                key={lane.id}
                className={
                  `ltw-lane ltw-state-${visualState}` +
                  (isHighlighted ? " is-highlighted" : "")
                }
                data-ltw-lane={lane.id}
                data-ltw-state={visualState}
              >
                <button
                  type="button"
                  className="ltw-lane-head"
                  aria-expanded={!isFolded}
                  onClick={() => toggleLaneFold(lane.id)}
                  title={`${lane.id}${tel?.model ? ` (${tel.model})` : ""} · ${lane.used_slots}/${lane.max_slots} slots`}
                >
                  <span
                    className={`ltw-pulse ltw-pulse-${visualState}`}
                    aria-hidden="true"
                  />
                  <span className="ltw-lane-id-col">
                    <span className="ltw-lane-id">{lane.id}</span>
                    {(tel?.model || tel?.engine_kind) && (
                      <span className="ltw-lane-model">
                        {tel?.model || tel?.engine_kind}
                      </span>
                    )}
                  </span>

                  <span className="ltw-spark-wrap" aria-hidden="true">
                    <svg
                      className="ltw-spark"
                      viewBox="0 0 82 18"
                      width="82"
                      height="18"
                      preserveAspectRatio="none"
                    >
                      <defs>
                        <linearGradient id={gradId} x1="0" y1="0" x2="0" y2="1">
                          <stop offset="0%" stopColor="currentColor" stopOpacity="0.34" />
                          <stop offset="100%" stopColor="currentColor" stopOpacity="0.02" />
                        </linearGradient>
                      </defs>
                      <path
                        d={spark.areaPath}
                        fill={`url(#${gradId})`}
                        className="ltw-spark-area"
                      />
                      <path
                        d={spark.linePath}
                        fill="none"
                        stroke="currentColor"
                        strokeWidth="1.4"
                        strokeLinecap="round"
                        strokeLinejoin="round"
                      />
                      {spark.count > 0 && (visualState === "decode" || visualState === "prefill") && (
                        <circle
                          cx={spark.lastX}
                          cy={spark.lastY}
                          r="2"
                          fill="currentColor"
                        />
                      )}
                    </svg>
                  </span>

                  <span className="ltw-tps-col" data-ltw-lane-tps={lane.id}>
                    {visualState === "down" ? (
                      <span className="ltw-tps-dim">offline</span>
                    ) : liveTokS > 0 ? (
                      <span className="ltw-tps-live">
                        <span className="ltw-tps-num">{Math.round(liveTokS)}</span>
                        <span className="ltw-tps-unit">tok/s</span>
                      </span>
                    ) : lastTokS > 0 ? (
                      <span className="ltw-tps-dim">
                        last {Math.round(lastTokS)} t/s
                      </span>
                    ) : meanTokS > 0 ? (
                      <span className="ltw-tps-dim">
                        avg {Math.round(meanTokS)} t/s
                      </span>
                    ) : (
                      <span className="ltw-tps-dim">idle</span>
                    )}
                  </span>
                </button>

                <div className="ltw-hw-strip">
                  <span className="ltw-hw-spec" title={hwSpec}>
                    {hwSpec || lane.host}
                  </span>
                  <span className="ltw-hw-badges">
                    {typeof tel?.kv_reuse_pct === "number" &&
                      Number.isFinite(tel.kv_reuse_pct) && (
                        <span className="ltw-micro-badge" title="KV cache reuse">
                          KV {Math.round(tel.kv_reuse_pct)}%
                        </span>
                      )}
                    {typeof tel?.mtp_accept_pct === "number" &&
                      Number.isFinite(tel.mtp_accept_pct) && (
                        <span className="ltw-micro-badge" title="MTP acceptance rate">
                          MTP {Math.round(tel.mtp_accept_pct)}%
                        </span>
                      )}
                    {typeof tel?.queued === "number" && tel.queued > 0 && (
                      <span className="ltw-micro-badge ltw-micro-warn" title="Queued requests">
                        Q {tel.queued}
                      </span>
                    )}
                  </span>
                </div>

                {!isFolded && (
                  <div className="ltw-slots" data-ltw-slots={lane.id}>
                    {slots.map((slot) => {
                      const st = (slot.state || "idle").toLowerCase();
                      const stLabel = SLOT_STATE_LABEL[st] ?? st.toUpperCase();
                      const occ = slot.occupant ?? null;
                      const win = slot.window_tokens > 0 ? slot.window_tokens : 0;
                      const held = Math.max(0, slot.held_tokens);
                      const fillPct =
                        win > 0 ? Math.min(100, Math.round((held / win) * 100)) : 0;
                      const fillTone =
                        fillPct >= 95
                          ? "crit"
                          : fillPct >= 80
                            ? "warn"
                            : "ok";
                      const occLabel =
                        occ?.tomte_name || occ?.title || "";

                      const occClickable = Boolean(occ?.thread_id && onSelectOccupant);

                      return (
                        <div
                          key={slot.slot}
                          className={`ltw-slot ltw-slot-${st}`}
                          data-ltw-slot={`${lane.id}:${slot.slot}`}
                        >
                          <span className="ltw-slot-id">S{slot.slot}</span>
                          <span className={`ltw-slot-state ltw-slot-st-${st}`}>
                            {stLabel}
                          </span>
                          {occ ? (
                            occClickable ? (
                              <button
                                type="button"
                                className="ltw-slot-occ"
                                title={`${occ.kind}: ${occ.title}${occ.model ? ` (${occ.model})` : ""}`}
                                onClick={() =>
                                  onSelectOccupant?.({
                                    thread_id: occ.thread_id,
                                    title: occ.title,
                                    kind: occ.kind,
                                    tomte_id: occ.tomte_id,
                                    tomte_name: occ.tomte_name,
                                    session_id: occ.session_id ?? `slot-${slot.slot}`,
                                    model: occ.model ?? tel?.model ?? "",
                                  })
                                }
                              >
                                <span className="ltw-slot-occ-kind">
                                  {occ.kind === "tomte" ? "tomte" : occ.kind}
                                </span>
                                <span className="ltw-slot-occ-title">
                                  {occLabel}
                                </span>
                              </button>
                            ) : (
                              <span className="ltw-slot-occ ltw-slot-occ-static">
                                <span className="ltw-slot-occ-kind">
                                  {occ.kind === "tomte" ? "tomte" : occ.kind}
                                </span>
                                <span className="ltw-slot-occ-title">
                                  {occLabel}
                                </span>
                              </span>
                            )
                          ) : (
                            <span className="ltw-slot-empty">
                              {st === "down" ? "offline" : "available"}
                            </span>
                          )}
                          <span
                            className="ltw-ctx"
                            title={
                              win > 0
                                ? `Context: ${held.toLocaleString()} / ${win.toLocaleString()} tokens (${fillPct}%)`
                                : "Context window"
                            }
                          >
                            {win > 0 && (
                              <>
                                <span className="ltw-ctx-bar" aria-hidden="true">
                                  <span
                                    className={`ltw-ctx-fill ltw-ctx-${fillTone}`}
                                    style={{ width: `${fillPct}%` }}
                                  />
                                </span>
                                <span className="ltw-ctx-num">
                                  {formatTokenCount(held)}/{formatTokenCount(win)}
                                </span>
                              </>
                            )}
                          </span>
                        </div>
                      );
                    })}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}
    </section>
  );
}
