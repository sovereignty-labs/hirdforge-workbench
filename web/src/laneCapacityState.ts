// Pure capacity logic for the lane capacity panel (Wave 1 / Lane 3).
// No DOM, no fetch, no module side effects — import-safe for vitest.
//
// Lane semantics (fleet topology, locked 2026-07):
//   swarm1 · cyber1  → 4× lanes (max_slots 4)
//   swarm2 · cyber2  → 2× lanes (max_slots 2)
//   clem             → 1× lane  (max_slots 1)
//
// The booking checker treats a lane as "coding-grade" when max_slots >= 2,
// and prefers those over 1-slot lanes when picking a fallback.

import type { LaneCapacityEntry } from "./laneCapacityApi";

// ---------------------------------------------------------------- severity ---

/**
 * Severity bucket for one lane, worst-first:
 *   down        — lane is not `up`
 *   overbooked  — used_slots exceeds max_slots (or the server flagged it)
 *   full        — used_slots equals max_slots
 *   busy        — some headroom left (used > 0)
 *   idle        — nothing running
 */
export function laneSeverity(
  lane: LaneCapacityEntry,
): "down" | "overbooked" | "full" | "busy" | "idle" {
  if (lane.state !== "up") return "down";
  if (lane.overbooked || lane.used_slots > lane.max_slots) return "overbooked";
  if (lane.used_slots >= lane.max_slots) return "full";
  if (lane.used_slots > 0) return "busy";
  return "idle";
}

// ------------------------------------------------------- legacy lane names ---

// Legacy aliases the older composer used, mapped onto the current lane ids.
const LEGACY_LANE_ALIASES: Record<string, string> = {
  dense1: "cyber2",
  fast: "cyber2",
  dense2: "swarm2",
  worker: "swarm2",
  flash1: "cyber1",
};

/** Trim, lowercase, and map legacy lane aliases onto current lane ids. */
export function normalizeLaneKey(modelOrLane: string): string {
  const key = modelOrLane.trim().toLowerCase();
  return LEGACY_LANE_ALIASES[key] ?? key;
}

// ------------------------------------------------------- lane meter ratio ---

/**
 * Fill fraction (0..1+) for one lane's slim proportional meter bar. 0 for a
 * down lane; 1.0+ when overbooked (the CSS clamps the visible fill). Pure
 * math — no DOM — so the panel and the unit tests share one source.
 */
export function laneMeterRatio(lane: LaneCapacityEntry): number {
  if (lane.state !== "up") return 0;
  if (lane.max_slots <= 0) return lane.used_slots > 0 ? 1 : 0;
  return lane.used_slots / lane.max_slots;
}

// ------------------------------------------------------------- slot pips -----

/**
 * One pip per slot for the pip bar: exactly Math.max(max_slots, used_slots)
 * pips, so an overbooked lane grows red pips past its capacity. When the lane
 * is at or over capacity, every occupied pip reads "full" (amber) and any pip
 * beyond max_slots reads "over" (red); otherwise occupied pips read "used"
 * (green) and the remaining pips read "free".
 */
export function formatSlotPips(
  lane: LaneCapacityEntry,
): Array<"used" | "full" | "over" | "free"> {
  const total = Math.max(lane.max_slots, lane.used_slots);
  const atOrOverCapacity = lane.used_slots >= lane.max_slots;
  const pips: Array<"used" | "full" | "over" | "free"> = [];
  for (let i = 0; i < total; i += 1) {
    if (i >= lane.max_slots) {
      pips.push("over");
    } else if (i < lane.used_slots) {
      pips.push(atOrOverCapacity ? "full" : "used");
    } else {
      pips.push("free");
    }
  }
  return pips;
}

// ------------------------------------------------------ booking checker -----

export interface LaneBookingCheck {
  ok: boolean;
  overbooked: boolean;
  projectedUsed: number;
  maxSlots: number;
  warning: string | null;
  suggestedLane: LaneCapacityEntry | null;
}

/**
 * Would adding `addingSlots` sessions to `targetLaneId` overbook it?
 *
 * Returns ok=false (plus a human warning and a suggested alternative lane)
 * when the target is down/disabled or the projection exceeds capacity. The
 * suggestion picks the best `up` lane: most free slots first, preferring
 * coding lanes (max_slots >= 2) over 1-slot lanes when tied.
 */
export function checkLaneBooking(
  lanes: LaneCapacityEntry[],
  targetLaneId: string,
  addingSlots: number = 1,
): LaneBookingCheck {
  const target = lanes.find((l) => l.id === targetLaneId) ?? null;
  const maxSlots = target?.max_slots ?? 0;
  const projectedUsed = (target?.used_slots ?? 0) + addingSlots;

  if (!target) {
    return {
      ok: false,
      overbooked: false,
      projectedUsed,
      maxSlots,
      warning: `Lane "${targetLaneId}" is not in the fleet.`,
      suggestedLane: pickBestLane(lanes, targetLaneId),
    };
  }
  if (target.state !== "up") {
    return {
      ok: false,
      overbooked: target.overbooked,
      projectedUsed,
      maxSlots: target.max_slots,
      warning: `Lane "${target.id}" is ${target.state}; pick another lane.`,
      suggestedLane: pickBestLane(lanes, target.id),
    };
  }
  const overbooked = projectedUsed > target.max_slots;
  if (overbooked || target.overbooked) {
    const over = projectedUsed - target.max_slots;
    return {
      ok: false,
      overbooked: true,
      projectedUsed,
      maxSlots: target.max_slots,
      warning:
        over > 0
          ? `Booking on "${target.id}" would overbook it: ${projectedUsed}/${target.max_slots} slots (+${over} over capacity).`
          : `Lane "${target.id}" is already overbooked (${target.used_slots}/${target.max_slots} slots).`,
      suggestedLane: pickBestLane(lanes, target.id),
    };
  }
  return {
    ok: true,
    overbooked: false,
    projectedUsed,
    maxSlots: target.max_slots,
    warning: null,
    suggestedLane: null,
  };
}

/**
 * Best available alternative lane: `up` lanes only, most free slots first,
 * coding lanes (max_slots >= 2) preferred over 1-slot lanes on a tie.
 * Excludes the lane the operator just tried.
 */
function pickBestLane(
  lanes: LaneCapacityEntry[],
  excludeLaneId: string,
): LaneCapacityEntry | null {
  const candidates = lanes
    .filter((l) => l.state === "up" && l.id !== excludeLaneId)
    .sort((a, b) => {
      // Coding lanes (>= 2 slots) beat 1-slot lanes first.
      const codingDelta = Number(b.max_slots >= 2) - Number(a.max_slots >= 2);
      if (codingDelta !== 0) return codingDelta;
      // Then most free slots first.
      return b.free_slots - a.free_slots;
    });
  return candidates[0] ?? null;
}