// Unit tests for LaneTelemetryWidget (Track U2).
// Pure-Node Vitest using react-dom/server renderToStaticMarkup + fake timers.

import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  buildSparklineGeometry,
  buildSubLaneSlots,
  computeFleetSummary,
  createTelemetryPoller,
  formatHardwareSpec,
  formatTokenCount,
  LaneTelemetryWidget,
  resolveLaneLiveState,
  TELEMETRY_POLL_MS,
} from "./LaneTelemetryWidget";
import type {
  LaneCapacityEntryWithTelemetry,
  LanesCapacityResponse,
} from "./widgetsApi";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function makeRichLane(
  overrides: Partial<LaneCapacityEntryWithTelemetry> = {},
): LaneCapacityEntryWithTelemetry {
  return {
    id: "swarm1",
    host: "node1",
    card: "3090",
    max_slots: 4,
    used_slots: 2,
    free_slots: 2,
    overbooked: false,
    state: "up",
    window_per_slot: 32768,
    occupants: [
      {
        thread_id: "t_101",
        title: "Refactor auth guard",
        kind: "project",
        session_id: "s_1",
        model: "qwen3-coder",
      },
      {
        thread_id: "t_102",
        title: "Nightly sweep",
        kind: "tomte",
        tomte_id: "tomte_1",
        tomte_name: "Nisse",
        session_id: "s_2",
        model: "qwen3-coder",
      },
    ],
    telemetry: {
      reachable: true,
      engine_kind: "sglang",
      model: "qwen3-coder",
      live_state: "decode",
      tok_s: 242.4,
      tok_s_mean: 210,
      last_tok_s: 230,
      tok_s_history: [120, 180, 210, 242.4],
      kv_reuse_pct: 95,
      mtp_accept_pct: 69,
      gpu_util_pct: 88,
      gpu_mem_used_mib: 24473,
      gpu_mem_total_mib: 24576,
      gpu_temp_c: 44,
      gpu_power_w: 31,
      gpu_power_limit_w: 350,
      queued: 1,
      sublanes: [
        {
          slot: 0,
          state: "decode",
          held_tokens: 12400,
          window_tokens: 32768,
          tok_s: 125,
          occupant: {
            thread_id: "t_101",
            title: "Refactor auth guard",
            kind: "project",
          },
        },
        {
          slot: 1,
          state: "prefill",
          held_tokens: 28000,
          window_tokens: 32768,
          tok_s: 117,
          occupant: {
            thread_id: "t_102",
            title: "Nightly sweep",
            kind: "tomte",
            tomte_id: "tomte_1",
            tomte_name: "Nisse",
          },
        },
        { slot: 2, state: "idle", held_tokens: 0, window_tokens: 32768 },
        { slot: 3, state: "idle", held_tokens: 0, window_tokens: 32768 },
      ],
    },
    ...overrides,
  };
}

describe("LaneTelemetryWidget pure helpers", () => {
  it("builds valid 60-point sparkline geometry without NaN", () => {
    const empty = buildSparklineGeometry(undefined);
    expect(empty.count).toBe(0);
    expect(empty.linePath).not.toContain("NaN");

    const single = buildSparklineGeometry([140]);
    expect(single.count).toBe(1);
    expect(single.latest).toBe(140);
    expect(single.linePath).not.toContain("NaN");

    const longHistory = Array.from({ length: 90 }, (_, i) => i * 3);
    const capped = buildSparklineGeometry(longHistory);
    expect(capped.count).toBe(60);
    expect(capped.peak).toBe(89 * 3);
    expect(capped.latest).toBe(89 * 3);
    expect(capped.areaPath).toContain("Z");
  });

  it("formats token counts and hardware specs cleanly", () => {
    expect(formatTokenCount(0)).toBe("0");
    expect(formatTokenCount(512)).toBe("512");
    expect(formatTokenCount(1400)).toBe("1.4k");
    expect(formatTokenCount(12400)).toBe("12k");
    expect(formatTokenCount(131072)).toBe("131k");

    const rich = makeRichLane();
    expect(formatHardwareSpec(rich)).toBe("3090 · 44°C · 31W · 23.9/24G");

    const legacy: LaneCapacityEntryWithTelemetry = {
      ...rich,
      telemetry: null,
    };
    expect(formatHardwareSpec(legacy)).toBe("3090 · node1");
  });

  it("degrades gracefully when telemetry is absent by synthesizing sublanes from max_slots/occupants", () => {
    const legacy = makeRichLane({ telemetry: undefined });
    const slots = buildSubLaneSlots(legacy);
    expect(slots).toHaveLength(4);
    expect(slots[0]!.slot).toBe(0);
    expect(slots[0]!.state).toBe("busy");
    expect(slots[0]!.occupant?.thread_id).toBe("t_101");
    expect(slots[1]!.occupant?.tomte_name).toBe("Nisse");
    expect(slots[2]!.state).toBe("idle");
    expect(slots[2]!.occupant).toBeNull();
    expect(slots[0]!.window_tokens).toBe(32768);
  });

  it("computes fleet summary and lane live states accurately", () => {
    const data: LanesCapacityResponse = {
      lanes: [
        makeRichLane(),
        makeRichLane({
          id: "clem",
          max_slots: 1,
          used_slots: 0,
          free_slots: 1,
          occupants: [],
          telemetry: {
            reachable: true,
            live_state: "idle",
            tok_s: 0,
            last_tok_s: 245,
          },
        }),
      ],
      total_used: 2,
      total_max: 5,
      updated_at: "2026-12-10T11:00:00Z",
    };
    const summary = computeFleetSummary(data);
    expect(summary.usedSlots).toBe(2);
    expect(summary.maxSlots).toBe(5);
    expect(Math.round(summary.fleetTokS)).toBe(242);
    expect(summary.anyDecoding).toBe(true);
    expect(resolveLaneLiveState(data.lanes[0]!)).toBe("decode");
    expect(resolveLaneLiveState(data.lanes[1]!)).toBe("idle");
  });
});

describe("createTelemetryPoller (2.5s active-only polling)", () => {
  it("polls at 2500ms ONLY while active and visible, with zero background tax when collapsed", () => {
    expect(TELEMETRY_POLL_MS).toBe(2500);
    const timers: Array<{ fn: () => void; ms: number; cleared: boolean }> = [];
    let visible = true;
    const onTick = vi.fn();

    const poller = createTelemetryPoller({
      onTick,
      isVisible: () => visible,
      setIntervalFn: (fn, ms) => {
        timers.push({ fn, ms, cleared: false });
        return timers.length;
      },
      clearIntervalFn: (id) => {
        const t = timers[id - 1];
        if (t) t.cleared = true;
      },
    });

    // Collapsed initially: zero polling.
    expect(poller.isRunning()).toBe(false);
    expect(onTick).toHaveBeenCalledTimes(0);

    // Open drawer -> immediate tick + 2.5s timer started.
    poller.setActive(true);
    expect(poller.isRunning()).toBe(true);
    expect(onTick).toHaveBeenCalledTimes(1);
    expect(timers[0]!.ms).toBe(2500);

    // Tab hidden -> interval callback skips polling.
    visible = false;
    timers[0]!.fn();
    expect(onTick).toHaveBeenCalledTimes(1);

    // Tab visible -> visibility handler + interval tick poll cleanly.
    visible = true;
    poller.handleVisibilityChange();
    expect(onTick).toHaveBeenCalledTimes(2);
    timers[0]!.fn();
    expect(onTick).toHaveBeenCalledTimes(3);

    // Collapse drawer -> clears timer immediately.
    poller.setActive(false);
    expect(poller.isRunning()).toBe(false);
    expect(timers[0]!.cleared).toBe(true);
  });
});

describe("LaneTelemetryWidget markup", () => {
  it("renders summary strip, 60-pt sparkline, hardware pills, and S0..S3 slot matrix", () => {
    const resp: LanesCapacityResponse = {
      fleet_tok_s: 242,
      total_used: 2,
      total_max: 5,
      updated_at: "2026-12-10T11:00:00Z",
      lanes: [
        makeRichLane(),
        makeRichLane({
          id: "cyber1",
          max_slots: 1,
          used_slots: 0,
          free_slots: 1,
          occupants: [],
          telemetry: {
            reachable: true,
            live_state: "idle",
            tok_s: 0,
            last_tok_s: 245,
            sublanes: [
              { slot: 0, state: "idle", held_tokens: 0, window_tokens: 32768 },
            ],
          },
        }),
      ],
    };

    const html = renderToStaticMarkup(
      <LaneTelemetryWidget
        active={false}
        initialData={resp}
        onSelectOccupant={() => {}}
      />,
    );

    expect(html).toContain("LOCAL FLEET");
    expect(html).toContain("2/5 SLOTS");
    expect(html).toContain("242 tok/s");
    expect(html).toContain("swarm1");
    expect(html).toContain("3090 · 44°C · 31W · 23.9/24G");
    expect(html).toContain("KV 95%");
    expect(html).toContain("MTP 69%");
    expect(html).toContain("S0");
    expect(html).toContain("S3");
    expect(html).toContain("DECODE");
    expect(html).toContain("Refactor auth guard");
    expect(html).toContain("Nisse");
    expect(html).toContain("12k/33k");
    expect(html).toContain("last 245 t/s");
    expect(html).toContain("<svg");
  });

  it("renders gracefully when telemetry is completely absent", () => {
    const resp: LanesCapacityResponse = {
      total_used: 1,
      total_max: 2,
      updated_at: "2026-12-10T11:00:00Z",
      lanes: [
        makeRichLane({
          id: "swarm2",
          max_slots: 2,
          used_slots: 1,
          free_slots: 1,
          telemetry: undefined,
          occupants: [
            {
              thread_id: "t_99",
              title: "Fallback slot",
              kind: "project",
              session_id: "s_99",
              model: "qwen3",
            },
          ],
        }),
      ],
    };

    const html = renderToStaticMarkup(
      <LaneTelemetryWidget active={false} initialData={resp} />,
    );
    expect(html).toContain("1/2 SLOTS");
    expect(html).toContain("S0");
    expect(html).toContain("S1");
    expect(html).toContain("Fallback slot");
    expect(html).toContain("3090 · node1");
  });

  it("renders a crisp error state with Retry instead of spinning forever on error", () => {
    const html = renderToStaticMarkup(
      <LaneTelemetryWidget
        active={false}
        initialData={null}
        initialError="parse lanes YAML: invalid syntax"
      />,
    );
    expect(html).toContain("Fleet telemetry unavailable");
    expect(html).toContain("parse lanes YAML: invalid syntax");
    expect(html).toContain("Retry");
    expect(html).not.toContain("Connecting to fleet telemetry…");
  });
});
