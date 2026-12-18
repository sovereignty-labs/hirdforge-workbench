// LaneCapacityPanel — persistent fleet lane capacity readout, pinned in the
// left-hand activity sidebar footer (PR C). Pure presentation + polling; all
// capacity logic lives in laneCapacityState.ts and the wire contract in
// laneCapacityApi.ts.
//
// Design notes (PR C high-craft pass — quiet, linear, zero emoji):
//   - Refined header: a 13px CPU mark + "Lanes" (title case, subtle tracking)
//     with a right-aligned tabular-nums total slot pill ("2 / 13").
//   - Each lane is a semantic <button> row: status dot, clean lane name, a
//     3px slim proportional meter on a --surface-2 track (accent → warn →
//     crit), and a crisp tabular-nums ratio. Full/over reads via color tint +
//     title tooltip, never shouty uppercase strings.
//   - Occupants expand under a hairline indent as quiet pills — no boxy cards.
//   - Auto-refresh every 5s while the tab is visible; degrades quietly.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { CpuIcon } from "./appIcons";
import {
  fetchLaneCapacity,
  type LaneCapacityEntry,
  type LaneCapacityResponse,
  type LaneOccupant,
} from "./laneCapacityApi";
import {
  checkLaneBooking,
  laneMeterRatio,
  laneSeverity,
  normalizeLaneKey,
} from "./laneCapacityState";
import "./laneCapacity.css";

/** Poll cadence while the tab is visible. */
const POLL_MS = 5_000;

export interface LaneCapacityPanelProps {
  /** Bump to force an immediate re-fetch (sessions/tomtes start/stop). */
  refreshKey?: number;
  /** Subtle highlight for the currently selected thread/Tomte's lane. */
  highlightLaneId?: string | null;
  /** Optional external overbooking banner above the lane list. */
  warningText?: string | null;
  onSelectOccupant?: (occ: LaneOccupant) => void;
  onSelectLane?: (lane: LaneCapacityEntry) => void;
  onCapacityUpdate?: (data: LaneCapacityResponse) => void;
  /** Start collapsed (default false). */
  defaultCollapsed?: boolean;
}

const SEV_TITLE: Record<string, string> = {
  down: "lane down",
  overbooked: "overbooked",
  full: "full",
  busy: "in use",
  idle: "idle",
};

export function LaneCapacityPanel(props: LaneCapacityPanelProps) {
  const {
    refreshKey = 0,
    highlightLaneId = null,
    warningText = null,
    onSelectOccupant,
    onSelectLane,
    onCapacityUpdate,
    defaultCollapsed = false,
  } = props;

  const [data, setData] = useState<LaneCapacityResponse | null>(null);
  const [collapsed, setCollapsed] = useState<boolean>(defaultCollapsed);
  const [expandedLaneId, setExpandedLaneId] = useState<string | null>(null);
  // Epoch guard: only the newest in-flight fetch may publish state.
  const reqEpoch = useRef(0);
  const abortRef = useRef<AbortController | null>(null);

  const refresh = useCallback(async () => {
    abortRef.current?.abort();
    const ac = new AbortController();
    abortRef.current = ac;
    const epoch = ++reqEpoch.current;
    try {
      const resp = await fetchLaneCapacity(ac.signal);
      if (epoch !== reqEpoch.current) return; // a newer request won
      setData(resp);
      onCapacityUpdate?.(resp);
    } catch {
      // Network errors degrade quietly: keep the last good snapshot, no
      // console spam (the poll retries on the next tick).
    }
  }, [onCapacityUpdate]);

  // Fetch on mount and whenever the operator bumps refreshKey.
  useEffect(() => {
    void refresh();
  }, [refresh, refreshKey]);

  // 5s poll while visible; pausing when the tab hides.
  useEffect(() => {
    const tick = () => {
      if (document.visibilityState === "visible") void refresh();
    };
    const id = window.setInterval(tick, POLL_MS);
    const onVis = () => {
      if (document.visibilityState === "visible") void refresh();
    };
    document.addEventListener("visibilitychange", onVis);
    return () => {
      window.clearInterval(id);
      document.removeEventListener("visibilitychange", onVis);
    };
  }, [refresh]);

  // Cleanup: abort any in-flight fetch and retire the epoch on unmount.
  useEffect(() => {
    return () => {
      reqEpoch.current += 1;
      abortRef.current?.abort();
      abortRef.current = null;
    };
  }, []);

  const lanes = data?.lanes ?? [];
  const totals = useMemo(() => {
    const used = data?.total_used ?? lanes.reduce((n, l) => n + l.used_slots, 0);
    const max = data?.total_max ?? lanes.reduce((n, l) => n + l.max_slots, 0);
    const overbooked = lanes.some((l) => laneSeverity(l) === "overbooked");
    const full = lanes.some((l) => laneSeverity(l) === "full");
    return { used, max, overbooked, full };
  }, [data, lanes]);

  const highlightKey = highlightLaneId ? normalizeLaneKey(highlightLaneId) : null;

  const toggleLane = (lane: LaneCapacityEntry) => {
    onSelectLane?.(lane);
    if (lane.occupants.length === 0) return;
    setExpandedLaneId((cur) => (cur === lane.id ? null : lane.id));
  };

  // The panel degrades to a quiet muted caption before the first snapshot.
  const body =
    data === null ? (
      <div className="lcp-empty">Connecting</div>
    ) : lanes.length === 0 ? (
      <div className="lcp-empty">No lanes configured</div>
    ) : (
      <div className="lcp-lanes">
        {lanes.map((lane) => {
          const sev = laneSeverity(lane);
          const ratio = laneMeterRatio(lane);
          const fillPct = Math.min(ratio, 1) * 100;
          const expanded = expandedLaneId === lane.id;
          const booking = checkLaneBooking(lanes, lane.id);
          const suggested = booking.suggestedLane;
          const cls = [
            "lcp-lane",
            `lcp-sev-${sev}`,
            highlightKey && normalizeLaneKey(lane.id) === highlightKey
              ? "lcp-highlight"
              : "",
          ]
            .filter(Boolean)
            .join(" ");
          const sevLabel = SEV_TITLE[sev] ?? sev;
          return (
            <div key={lane.id} className="lcp-lane-wrap" data-lane-id={lane.id}>
              <button
                type="button"
                className={cls}
                aria-expanded={lane.occupants.length > 0 ? expanded : undefined}
                title={`${lane.id} — ${sevLabel} (${lane.used_slots}/${lane.max_slots}) · ${lane.host} ${lane.card}`}
                onClick={() => toggleLane(lane)}
              >
                <span className={`lcp-dot lcp-dot-${sev}`} aria-hidden="true" />
                <span className="lcp-lane-name">{lane.id}</span>
                <span className="lcp-meter" aria-hidden="true">
                  <span
                    className={`lcp-meter-fill lcp-meter-${sev}`}
                    style={{
                      width: `${fillPct}%`,
                      // Overbooked: the meter reads over-capacity with a hair
                      // of extra tint beyond the track end.
                      ...(lane.used_slots > lane.max_slots
                        ? { boxShadow: "inset 0 0 0 1px var(--crit)" }
                        : null),
                    }}
                  />
                </span>
                <span className={`lcp-ratio lcp-ratio-${sev}`}>
                  {lane.used_slots}/{lane.max_slots}
                </span>
              </button>
              {!booking.ok && booking.warning && (
                <div className="lcp-lane-warning" role="status">
                  {booking.warning}
                  {suggested ? ` Try ${suggested.id}.` : ""}
                </div>
              )}
              {expanded && lane.occupants.length > 0 && (
                <ul className="lcp-occupants">
                  {lane.occupants.map((occ) => (
                    <li key={occ.session_id}>
                      <button
                        type="button"
                        className="lcp-occupant"
                        onClick={(e) => {
                          e.stopPropagation();
                          onSelectOccupant?.(occ);
                        }}
                        title={occ.title}
                      >
                        <span className={`lcp-occ-kind lcp-occ-${occ.kind}`}>
                          {occ.kind}
                        </span>
                        <span className="lcp-occ-title">{occ.title}</span>
                        <span className="lcp-occ-model">{occ.model}</span>
                      </button>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          );
        })}
      </div>
    );

  const pillCls = [
    "lcp-pill",
    totals.overbooked ? "lcp-pill-over" : totals.full ? "lcp-pill-full" : "",
  ]
    .filter(Boolean)
    .join(" ");

  return (
    <aside
      className={"lcp" + (collapsed ? " lcp-collapsed" : "")}
      data-lane-capacity
    >
      <button
        type="button"
        className="lcp-header"
        onClick={() => setCollapsed((c) => !c)}
        aria-expanded={!collapsed}
      >
        <span className="lcp-title">
          <CpuIcon size={13} />
          Lanes
        </span>
        <span className={pillCls}>
          {totals.used} / {totals.max}
        </span>
      </button>
      {!collapsed && (
        <div className="lcp-body">
          {warningText && (
            <div className="lcp-banner" role="alert">
              {warningText}
            </div>
          )}
          {body}
        </div>
      )}
    </aside>
  );
}