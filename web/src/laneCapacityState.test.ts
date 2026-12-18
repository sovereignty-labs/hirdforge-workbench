// Pure-Node unit tests for laneCapacityState (Wave 1 / Lane 3).
// No jsdom, no node:fs — the state module imports only a type from the API
// module, so this file stays import-safe under plain vitest.
import { describe, expect, it } from "vitest";
import type { LaneCapacityEntry } from "./laneCapacityApi";
import {
  checkLaneBooking,
  formatSlotPips,
  laneMeterRatio,
  laneSeverity,
  normalizeLaneKey,
} from "./laneCapacityState";

function lane(over: Partial<LaneCapacityEntry> & { id: string }): LaneCapacityEntry {
  const max_slots = over.max_slots ?? 2;
  const used_slots = over.used_slots ?? 0;
  return {
    host: "host-b",
    card: "PRO4000",
    max_slots,
    used_slots,
    free_slots: Math.max(0, max_slots - used_slots),
    overbooked: false,
    state: "up",
    occupants: [],
    ...over,
  };
}

// ------------------------------------------------------------ laneSeverity ---

describe("laneSeverity", () => {
  it("marks non-up lanes as down regardless of usage", () => {
    expect(laneSeverity(lane({ id: "clem", state: "down", used_slots: 0 }))).toBe("down");
    expect(laneSeverity(lane({ id: "clem", state: "disabled", used_slots: 1 }))).toBe("down");
  });
  it("flags overbooked lanes (server flag or used > max)", () => {
    expect(laneSeverity(lane({ id: "swarm2", max_slots: 2, used_slots: 2, overbooked: true }))).toBe("overbooked");
    expect(laneSeverity(lane({ id: "swarm2", max_slots: 2, used_slots: 3 }))).toBe("overbooked");
  });
  it("reports full when used equals max with headroom gone", () => {
    expect(laneSeverity(lane({ id: "swarm2", max_slots: 2, used_slots: 2 }))).toBe("full");
    expect(laneSeverity(lane({ id: "swarm1", max_slots: 4, used_slots: 4 }))).toBe("full");
  });
  it("reports busy with any headroom left", () => {
    expect(laneSeverity(lane({ id: "swarm1", max_slots: 4, used_slots: 1 }))).toBe("busy");
    expect(laneSeverity(lane({ id: "swarm1", max_slots: 4, used_slots: 3 }))).toBe("busy");
  });
  it("reports idle when nothing runs", () => {
    expect(laneSeverity(lane({ id: "cyber1", max_slots: 4, used_slots: 0 }))).toBe("idle");
  });
});

// -------------------------------------------------------- normalizeLaneKey ---

describe("normalizeLaneKey", () => {
  it("maps legacy aliases onto current lane ids", () => {
    expect(normalizeLaneKey("dense1")).toBe("cyber2");
    expect(normalizeLaneKey("fast")).toBe("cyber2");
    expect(normalizeLaneKey("dense2")).toBe("swarm2");
    expect(normalizeLaneKey("worker")).toBe("swarm2");
    expect(normalizeLaneKey("flash1")).toBe("cyber1");
  });
  it("trims and lowercases", () => {
    expect(normalizeLaneKey("  Swarm1 ")).toBe("swarm1");
    expect(normalizeLaneKey("CLEM")).toBe("clem");
    expect(normalizeLaneKey("Cyber2")).toBe("cyber2");
  });
  it("passes unknown keys through unchanged (lowercased)", () => {
    expect(normalizeLaneKey("qwen4")).toBe("qwen4");
    expect(normalizeLaneKey("")).toBe("");
  });
  it("alias matching is case-insensitive after trim", () => {
    expect(normalizeLaneKey(" Dense1 ")).toBe("cyber2");
    expect(normalizeLaneKey("FLASH1")).toBe("cyber1");
  });
});

// ---------------------------------------------------------- formatSlotPips ---

describe("formatSlotPips", () => {
  it("renders exactly max_slots pips for an empty lane", () => {
    expect(formatSlotPips(lane({ id: "swarm1", max_slots: 4, used_slots: 0 }))).toEqual([
      "free",
      "free",
      "free",
      "free",
    ]);
    expect(formatSlotPips(lane({ id: "clem", max_slots: 1, used_slots: 0 }))).toEqual(["free"]);
  });
  it("marks occupied pips used while headroom remains", () => {
    expect(
      formatSlotPips(lane({ id: "swarm1", max_slots: 4, used_slots: 2 })),
    ).toEqual(["used", "used", "free", "free"]);
  });
  it("marks the completing pip full at exactly capacity", () => {
    expect(
      formatSlotPips(lane({ id: "swarm2", max_slots: 2, used_slots: 2 })),
    ).toEqual(["full", "full"]);
    expect(
      formatSlotPips(lane({ id: "clem", max_slots: 1, used_slots: 1 })),
    ).toEqual(["full"]);
  });
  it("grows over pips past capacity when overbooked", () => {
    // Math.max(max, used) pips: 3 for a 2-slot lane running 3 sessions.
    expect(
      formatSlotPips(lane({ id: "swarm2", max_slots: 2, used_slots: 3 })),
    ).toEqual(["full", "full", "over"]);
    expect(
      formatSlotPips(lane({ id: "swarm1", max_slots: 4, used_slots: 6 })),
    ).toEqual(["full", "full", "full", "full", "over", "over"]);
  });
  it("renders one pip for the 1x lane", () => {
    expect(formatSlotPips(lane({ id: "clem", max_slots: 1, used_slots: 1 }))).toHaveLength(1);
  });
});

// -------------------------------------------------------- checkLaneBooking ---

const fleet = (): LaneCapacityEntry[] => [
  lane({ id: "swarm1", host: "host-a", card: "3090", max_slots: 4, used_slots: 2 }),
  lane({ id: "cyber1", host: "host-a", card: "3090", max_slots: 4, used_slots: 4 }),
  lane({ id: "swarm2", host: "host-b", card: "PRO4000", max_slots: 2, used_slots: 1 }),
  lane({ id: "cyber2", host: "host-b", card: "PRO4000", max_slots: 2, used_slots: 0 }),
  lane({ id: "clem", host: "clem", card: "iGPU", max_slots: 1, used_slots: 0 }),
];

// -------------------------------------------------------- laneMeterRatio ---

describe("laneMeterRatio", () => {
  it("returns the used/max fill fraction for an up lane", () => {
    expect(laneMeterRatio(lane({ id: "swarm1", max_slots: 4, used_slots: 2 }))).toBe(0.5);
    expect(laneMeterRatio(lane({ id: "cyber2", max_slots: 2, used_slots: 0 }))).toBe(0);
    expect(laneMeterRatio(lane({ id: "cyber1", max_slots: 4, used_slots: 4 }))).toBe(1);
  });
  it("returns 1+ when overbooked so the meter reads past capacity", () => {
    expect(laneMeterRatio(lane({ id: "swarm2", max_slots: 2, used_slots: 3 }))).toBe(1.5);
  });
  it("returns 0 for a down lane regardless of usage", () => {
    expect(laneMeterRatio(lane({ id: "clem", state: "down", max_slots: 1, used_slots: 1 }))).toBe(0);
  });
  it("handles a zero-capacity lane without dividing by zero", () => {
    expect(laneMeterRatio(lane({ id: "x", max_slots: 0, used_slots: 0 }))).toBe(0);
    expect(laneMeterRatio(lane({ id: "x", max_slots: 0, used_slots: 2 }))).toBe(1);
  });
});

describe("checkLaneBooking", () => {
  it("accepts a booking with headroom", () => {
    const res = checkLaneBooking(fleet(), "swarm1");
    expect(res.ok).toBe(true);
    expect(res.overbooked).toBe(false);
    expect(res.projectedUsed).toBe(3);
    expect(res.maxSlots).toBe(4);
    expect(res.warning).toBeNull();
    expect(res.suggestedLane).toBeNull();
  });
  it("accepts the last free slot without complaint", () => {
    const res = checkLaneBooking(fleet(), "swarm2");
    expect(res.ok).toBe(true);
    expect(res.projectedUsed).toBe(2);
    expect(res.maxSlots).toBe(2);
  });
  it("rejects a booking that exceeds capacity with a clear warning", () => {
    const res = checkLaneBooking(fleet(), "cyber1"); // 4/4 full
    expect(res.ok).toBe(false);
    expect(res.overbooked).toBe(true);
    expect(res.projectedUsed).toBe(5);
    expect(res.maxSlots).toBe(4);
    expect(res.warning).toContain("cyber1");
    expect(res.warning).toContain("overbook");
  });
  it("honors addingSlots > 1", () => {
    const res = checkLaneBooking(fleet(), "swarm2", 2); // 1 used + 2 = 3 > 2
    expect(res.ok).toBe(false);
    expect(res.projectedUsed).toBe(3);
    expect(res.warning).toContain("+1 over capacity");
  });
  it("rejects bookings on down or disabled lanes", () => {
    const lanes = fleet().map((l) =>
      l.id === "cyber2" ? { ...l, state: "down" as const } : l,
    );
    const res = checkLaneBooking(lanes, "cyber2");
    expect(res.ok).toBe(false);
    expect(res.warning).toContain("down");
    // Most free slots first among up lanes: swarm1 has 2 free, cyber1 0,
    // swarm2 1, clem 1 → swarm1 wins.
    expect(res.suggestedLane?.id).toBe("swarm1");
  });
  it("rejects unknown lanes", () => {
    const res = checkLaneBooking(fleet(), "nope");
    expect(res.ok).toBe(false);
    expect(res.warning).toContain("nope");
  });
  it("suggests the coding lane with the most free slots first", () => {
    // cyber1 is full; swarm1 has 2 free, cyber2 2 free, clem 1 free.
    // swarm1 and cyber2 tie at 2 free → coding lanes (max>=2) are both
    // eligible; first in the tie is swarm1 by fleet order... but cyber1
    // (4 slots, 0 free) is excluded because it has no free slots only after
    // the sort. Verify the winner is a >=2-slot lane with max free slots.
    const res = checkLaneBooking(fleet(), "cyber1");
    expect(res.suggestedLane).not.toBeNull();
    expect(res.suggestedLane!.max_slots).toBeGreaterThanOrEqual(2);
    const bestFree = Math.max(
      ...fleet().filter((l) => l.state === "up" && l.id !== "cyber1").map((l) => l.free_slots),
    );
    expect(res.suggestedLane!.free_slots).toBe(bestFree);
  });
  it("prefers a 2-slot lane over the 1-slot lane when tied on free slots", () => {
    const lanes = [
      lane({ id: "clem", host: "clem", card: "iGPU", max_slots: 1, used_slots: 0 }),
      lane({ id: "swarm2", host: "host-b", card: "PRO4000", max_slots: 2, used_slots: 0 }),
      lane({ id: "swarm1", host: "host-a", card: "3090", max_slots: 4, used_slots: 4 }),
      lane({ id: "cyber1", host: "host-a", card: "3090", max_slots: 4, used_slots: 4 }),
      lane({ id: "cyber2", host: "host-b", card: "PRO4000", max_slots: 2, used_slots: 1 }),
    ];
    const res = checkLaneBooking(lanes, "cyber1");
    // swarm2 and clem both have 0 free after? swarm2: free=2, clem: free=1.
    // swarm2 wins outright; the tie-break matters when free counts match.
    expect(res.suggestedLane?.id).toBe("swarm2");
  });
  it("tie-breaks equal free slots toward the coding lane (>= 2 slots)", () => {
    // swarm2 and clem both have 1 free slot; clem has max_slots 2 (coding)
    // and swarm2 max_slots 1, so clem must win despite appearing first.
    const lanes = [
      lane({ id: "swarm2", host: "host-b", card: "PRO4000", max_slots: 1, used_slots: 0 }),
      lane({ id: "clem", host: "clem", card: "iGPU", max_slots: 2, used_slots: 1 }),
    ];
    const res = checkLaneBooking(lanes, "cyber1");
    expect(res.suggestedLane?.id).toBe("clem");
  });
  it("returns no suggestion when every other lane is down", () => {
    const lanes = fleet().map((l) =>
      l.id === "swarm1" ? l : { ...l, state: "disabled" as const },
    );
    const res = checkLaneBooking(lanes, "swarm1", 3);
    expect(res.ok).toBe(false);
    expect(res.suggestedLane).toBeNull();
  });
  it("flags an already-overbooked lane even for a legal add", () => {
    // Server-flagged overbooked at capacity: projected 3 > max 2 also trips
    // the over count, so use a lane where the add stays within max but the
    // server still flags it (used == max, overbooked flag set by backend).
    const lanes = fleet().map((l) =>
      l.id === "swarm2" ? { ...l, used_slots: 2, free_slots: 0, overbooked: true } : l,
    );
    const res = checkLaneBooking(lanes, "swarm2");
    expect(res.ok).toBe(false);
    expect(res.overbooked).toBe(true);
    // projectedUsed (3) exceeds max (2), so the "would overbook" wording fits.
    expect(res.warning).toContain("swarm2");
  });
  it("reports already-overbooked wording when the add stays within max", () => {
    // A 4-slot lane flagged overbooked by the backend while at 2/4 used:
    // adding 1 stays within max, but the lane is already over capacity in
    // the server's view (e.g. reservations), so the check must still refuse.
    const lanes = fleet().map((l) =>
      l.id === "cyber2" ? { ...l, used_slots: 1, overbooked: true } : l,
    );
    const res = checkLaneBooking(lanes, "cyber2");
    expect(res.ok).toBe(false);
    expect(res.overbooked).toBe(true);
    expect(res.warning).toContain("already overbooked");
  });
});