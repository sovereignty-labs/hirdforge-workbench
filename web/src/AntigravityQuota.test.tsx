// Vitest unit tests for the Antigravity quota readout (Deliverable 1).
//
// The repo runs Vitest in the node environment (no jsdom installed), so
// markup assertions use react-dom/server's renderToStaticMarkup (matching
// hostExecElevated.test.tsx). Fetch/polling behavior is exercised against a
// minimal hook driver with a fake clock, still DOM-free.

import { act } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { AntigravityQuota, createQuotaPoller } from "./AntigravityQuota";
import {
  clampPercent,
  formatResetCountdown,
  isEpochResetTime,
  pickHeaderSummary,
  quotaTone,
  sortBuckets,
  type AntigravityUsage,
  type AntigravityUsageGroup,
} from "./antigravityUsage";

const NOW_MS = Date.parse("2026-12-05T12:00:00Z");
const EPOCH = "1970-01-01T00:00:00Z";

function makeGroups(): AntigravityUsageGroup[] {
  return [
    {
      name: "Gemini Models",
      description: "Antigravity Gemini quota",
      buckets: [
        {
          id: "gemini-5h",
          name: "Gemini 5h",
          window: "5h",
          remaining_fraction: 0.82,
          reset_time: "2026-12-05T17:00:00Z",
        },
        {
          id: "gemini-weekly",
          name: "Gemini Weekly",
          window: "weekly",
          remaining_fraction: 0.81,
          reset_time: EPOCH,
        },
      ],
    },
    {
      name: "Claude and GPT models",
      description: "Claude/GPT quota",
      buckets: [
        {
          id: "claude-5h",
          name: "Claude 5h",
          window: "5h",
          remaining_fraction: 0.35,
          reset_time: "2026-12-05T12:45:00Z",
        },
        {
          id: "claude-weekly",
          name: "Claude Weekly",
          window: "weekly",
          remaining_fraction: 0.05,
          reset_time: "2026-12-12T12:00:00Z",
        },
      ],
    },
  ];
}

function makeUsage(overrides: Partial<AntigravityUsage> = {}): AntigravityUsage {
  return {
    available: true,
    signed_in: true,
    fetched_at: "2026-12-05T11:58:00Z",
    stale: false,
    groups: makeGroups(),
    ...overrides,
  };
}

// --- minimal DOM-free hook driver -------------------------------------------

interface FakeTimer {
  fn: () => void;
  ms: number;
  cancelled: boolean;
}

let fakeTimers: FakeTimer[] = [];
let visibilityState = "visible";

function installFakeTimers(): void {
  fakeTimers = [];
  const setIntervalStub = (fn: () => void, ms: number): number => {
    fakeTimers.push({ fn, ms, cancelled: false });
    return fakeTimers.length;
  };
  const clearIntervalStub = (id: number): void => {
    const timer = fakeTimers[id - 1];
    if (timer) timer.cancelled = true;
  };
  vi.stubGlobal("setInterval", setIntervalStub);
  vi.stubGlobal("clearInterval", clearIntervalStub);
  vi.stubGlobal("window", { setInterval: setIntervalStub, clearInterval: clearIntervalStub });
  // Getter so tests can flip visibilityState after install.
  vi.stubGlobal("document", {
    get visibilityState() {
      return visibilityState;
    },
  });
}

/** Run the active (non-cancelled) interval callbacks that match `ms`. */
function fireTimersWithMs(ms: number): void {
  for (const timer of fakeTimers) {
    if (!timer.cancelled && timer.ms === ms) timer.fn();
  }
}

function activeTimers(): FakeTimer[] {
  return fakeTimers.filter((t) => !t.cancelled);
}

beforeEach(() => {
  visibilityState = "visible";
  installFakeTimers();
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("clampPercent", () => {
  it("clamps to 0..1 and rounds to integer percent", () => {
    expect(clampPercent(0.824)).toBe(82);
    expect(clampPercent(0.5)).toBe(50);
    expect(clampPercent(0)).toBe(0);
    expect(clampPercent(1)).toBe(100);
    expect(clampPercent(1.7)).toBe(100);
    expect(clampPercent(-0.3)).toBe(0);
    expect(clampPercent(NaN)).toBe(0);
  });
});

describe("quotaTone", () => {
  it("uses good/warn/crit thresholds at 0.5 and 0.2", () => {
    expect(quotaTone(1)).toBe("good");
    expect(quotaTone(0.82)).toBe("good");
    expect(quotaTone(0.5)).toBe("good");
    expect(quotaTone(0.49)).toBe("warn");
    expect(quotaTone(0.2)).toBe("warn");
    expect(quotaTone(0.19)).toBe("crit");
    expect(quotaTone(0)).toBe("crit");
  });
});

describe("isEpochResetTime", () => {
  it("treats empty, invalid, and epoch resets as no-reset", () => {
    expect(isEpochResetTime(undefined)).toBe(true);
    expect(isEpochResetTime("")).toBe(true);
    expect(isEpochResetTime("not-a-date")).toBe(true);
    expect(isEpochResetTime("0")).toBe(true);
    expect(isEpochResetTime("-1000")).toBe(true);
    expect(isEpochResetTime(EPOCH)).toBe(true);
    expect(isEpochResetTime("1969-12-31T23:59:59Z")).toBe(true);
  });

  it("accepts real future timestamps", () => {
    expect(isEpochResetTime("2026-12-05T17:00:00Z")).toBe(false);
    expect(isEpochResetTime("1767273600")).toBe(false); // 2025-08-02 epoch seconds
  });
});

describe("formatResetCountdown", () => {
  it("hides epoch resets as Full / Ready", () => {
    expect(formatResetCountdown(EPOCH, NOW_MS)).toBe("Full / Ready");
    expect(formatResetCountdown(undefined, NOW_MS)).toBe("Full / Ready");
    expect(formatResetCountdown("", NOW_MS)).toBe("Full / Ready");
  });

  it("formats calm countdowns", () => {
    expect(formatResetCountdown("2026-12-10T13:00:00Z", NOW_MS)).toBe("Resets in 5d 1h");
    expect(formatResetCountdown("2026-12-05T14:30:00Z", NOW_MS)).toBe("Resets in 2h 30m");
    expect(formatResetCountdown("2026-12-05T12:45:00Z", NOW_MS)).toBe("Resets in 45m");
    expect(formatResetCountdown("2026-12-05T12:00:30Z", NOW_MS)).toBe("Resets in <1m");
  });

  it("shows Refreshing soon for past targets", () => {
    expect(formatResetCountdown("2026-12-05T11:00:00Z", NOW_MS)).toBe("Refreshing soon");
  });
});

describe("pickHeaderSummary", () => {
  it("prefers the Gemini group and formats AGY 82% · 81%", () => {
    const summary = pickHeaderSummary(makeGroups());
    expect(summary.fiveHour).toBe(82);
    expect(summary.weekly).toBe(81);
    expect(summary.worstFraction).toBe(0.81);
    expect(summary.label).toBe("AGY 82% · 81%");
  });

  it("falls back to the first group with buckets when no Gemini group", () => {
    const summary = pickHeaderSummary([
      {
        name: "Claude and GPT models",
        buckets: [
          { id: "claude-weekly", name: "Claude Weekly", window: "weekly", remaining_fraction: 0.9 },
        ],
      },
    ]);
    expect(summary.fiveHour).toBeNull();
    expect(summary.weekly).toBe(90);
    expect(summary.label).toBe("AGY 90%");
  });

  it("matches 5h/weekly buckets by id suffix when window is missing", () => {
    const summary = pickHeaderSummary([
      {
        name: "Gemini Models",
        buckets: [
          { id: "agy-5h", name: "5h", window: "", remaining_fraction: 0.6 },
          { id: "agy-weekly", name: "Weekly", window: "", remaining_fraction: 0.4 },
        ],
      },
    ]);
    expect(summary.label).toBe("AGY 60% · 40%");
    expect(summary.worstFraction).toBe(0.4);
  });

  it("degrades to plain AGY with no usable buckets", () => {
    expect(pickHeaderSummary([]).label).toBe("AGY");
    expect(pickHeaderSummary([{ name: "Empty", buckets: [] }]).label).toBe("AGY");
  });
});

describe("sortBuckets", () => {
  it("puts 5h before weekly, preserving relative order otherwise", () => {
    const buckets = [
      { id: "x-weekly", name: "W", window: "weekly", remaining_fraction: 0.5 },
      { id: "x-5h", name: "F", window: "5h", remaining_fraction: 0.9 },
      { id: "other", name: "O", window: "daily", remaining_fraction: 0.1 },
    ];
    const sorted = sortBuckets(buckets);
    expect(sorted.map((b) => b.id)).toEqual(["x-5h", "x-weekly", "other"]);
  });

  it("does not mutate the input array", () => {
    const buckets = [
      { id: "x-weekly", name: "W", window: "weekly", remaining_fraction: 0.5 },
      { id: "x-5h", name: "F", window: "5h", remaining_fraction: 0.9 },
    ];
    sortBuckets(buckets);
    expect(buckets[0].id).toBe("x-weekly");
  });
});

describe("AntigravityQuota rendering", () => {
  it("renders nothing when hidden (no usage, unavailable, or signed out)", () => {
    const fetchUsage = async () => makeUsage();
    expect(renderToStaticMarkup(<AntigravityQuota fetchUsage={fetchUsage} initialUsage={null} />)).toBe("");
    expect(
      renderToStaticMarkup(
        <AntigravityQuota fetchUsage={fetchUsage} initialUsage={makeUsage({ available: false })} />,
      ),
    ).toBe("");
    expect(
      renderToStaticMarkup(
        <AntigravityQuota fetchUsage={fetchUsage} initialUsage={makeUsage({ signed_in: false })} />,
      ),
    ).toBe("");
  });

  it("renders the compact header readout with the worst-tone dot", () => {
    const html = renderToStaticMarkup(
      <AntigravityQuota fetchUsage={async () => makeUsage()} initialUsage={makeUsage()} />,
    );
    expect(html).toContain('class="btn btn-quiet agy-quota-btn"');
    expect(html).toContain("data-agy-quota-btn");
    expect(html).toContain('aria-expanded="false"');
    expect(html).toContain('aria-haspopup="dialog"');
    expect(html).toContain("AGY 82% · 81%");
    expect(html).toContain('class="mono agy-quota-label"');
    // Gemini group worst is 0.81 -> good.
    expect(html).toContain('class="dot agy-quota-dot-good"');
    expect(html).not.toContain("agy-quota-pop");
  });

  it("shows a crit dot when the worst fraction is below 0.2", () => {
    const html = renderToStaticMarkup(
      <AntigravityQuota
        fetchUsage={async () => makeUsage()}
        initialUsage={
          makeUsage({
            groups: [
              {
                name: "Gemini Models",
                buckets: [
                  { id: "gemini-5h", name: "5h", window: "5h", remaining_fraction: 0.1 },
                  { id: "gemini-weekly", name: "Weekly", window: "weekly", remaining_fraction: 0.9 },
                ],
              },
            ],
          })
        }
      />,
    );
    expect(html).toContain('class="dot agy-quota-dot-crit"');
    expect(html).toContain("AGY 10% · 90%");
  });

  it("renders the open popover with groups, bars, countdowns, and refresh", () => {
    const html = renderToStaticMarkup(
      <AntigravityQuota
        fetchUsage={async () => makeUsage()}
        initialUsage={makeUsage()}
        initialOpen={true}
        nowMs={NOW_MS}
      />,
    );
    expect(html).toContain('class="agy-quota-pop"');
    expect(html).toContain('role="dialog"');
    expect(html).toContain('aria-label="Antigravity quota"');
    expect(html).toContain("data-agy-quota-popover");
    expect(html).toContain("Antigravity Quota");
    expect(html).toContain("Gemini Models");
    expect(html).toContain("Claude and GPT models");
    expect(html).toContain("data-agy-quota-refresh");
    expect(html).toContain(">Refresh</button>");

    // Progress bars with tone classes and widths.
    expect(html).toContain('class="agy-quota-bar"');
    expect(html).toContain('class="agy-quota-fill agy-quota-tone-good" style="width:82%"');
    expect(html).toContain('class="agy-quota-fill agy-quota-tone-warn" style="width:35%"');
    expect(html).toContain('class="agy-quota-fill agy-quota-tone-crit" style="width:5%"');

    // Countdowns: epoch hides cleanly, active resets format.
    expect(html).toContain("Full / Ready");
    expect(html).not.toContain("1970");
    expect(html).toContain("Resets in 5h 0m");
    expect(html).toContain("Resets in 45m");
    expect(html).toContain("Resets in 7d 0h");
  });

  it("renders the stale badge and calm error footer when stale with an error", () => {
    const html = renderToStaticMarkup(
      <AntigravityQuota
        fetchUsage={async () => makeUsage()}
        initialUsage={makeUsage({ stale: true, error: "harness timed out" })}
        initialOpen={true}
        nowMs={NOW_MS}
      />,
    );
    expect(html).toContain("data-agy-quota-stale");
    expect(html).toContain("stale");
    expect(html).toContain("harness timed out");
  });
});

describe("createQuotaPoller", () => {
  it("fetches on start and polls on the interval while visible", async () => {
    const usage = makeUsage();
    const fetchMock = vi.fn().mockResolvedValue(usage);
    const onUsage = vi.fn();
    const poller = createQuotaPoller(fetchMock, 180_000, onUsage);

    poller.start();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledWith(false);
    expect(activeTimers()).toHaveLength(1);
    expect(activeTimers()[0].ms).toBe(180_000);

    await act(async () => {});
    expect(onUsage).toHaveBeenCalledWith(usage);

    fireTimersWithMs(180_000);
    await act(async () => {});
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(onUsage).toHaveBeenCalledTimes(2);

    poller.stop();
    expect(activeTimers()).toHaveLength(0);
    fireTimersWithMs(180_000);
    await act(async () => {});
    expect(fetchMock).toHaveBeenCalledTimes(2); // stopped: no more polls
  });

  it("skips polls while the tab is hidden and resumes when visible", async () => {
    const usage = makeUsage();
    const fetchMock = vi.fn().mockResolvedValue(usage);
    const onUsage = vi.fn();
    const poller = createQuotaPoller(fetchMock, 60_000, onUsage);

    poller.start();
    await act(async () => {});
    expect(fetchMock).toHaveBeenCalledTimes(1);

    visibilityState = "hidden";
    fireTimersWithMs(60_000);
    await act(async () => {});
    expect(fetchMock).toHaveBeenCalledTimes(1); // hidden: skipped

    visibilityState = "visible";
    fireTimersWithMs(60_000);
    await act(async () => {});
    expect(fetchMock).toHaveBeenCalledTimes(2); // visible again: polls

    poller.stop();
  });

  it("swallows network errors quietly and keeps polling", async () => {
    const usage = makeUsage();
    const fetchMock = vi
      .fn()
      .mockRejectedValueOnce(new Error("network down"))
      .mockResolvedValueOnce(usage)
      .mockRejectedValueOnce(new Error("still down"))
      .mockResolvedValueOnce(usage);
    const onUsage = vi.fn();
    const poller = createQuotaPoller(fetchMock, 30_000, onUsage);

    poller.start();
    await act(async () => {});
    expect(onUsage).not.toHaveBeenCalled(); // first fetch failed: nothing shown

    fireTimersWithMs(30_000);
    await act(async () => {});
    expect(onUsage).toHaveBeenCalledTimes(1); // recovery: prior+new usage flows

    fireTimersWithMs(30_000);
    await act(async () => {});
    expect(onUsage).toHaveBeenCalledTimes(1); // failure keeps last good usage

    fireTimersWithMs(30_000);
    await act(async () => {});
    expect(onUsage).toHaveBeenCalledTimes(2);

    poller.stop();
  });

  it("does not deliver usage after stop (unmounted component safety)", async () => {
    const pending: Array<(u: AntigravityUsage) => void> = [];
    const fetchMock = vi.fn(
      () =>
        new Promise<AntigravityUsage>((resolve) => {
          pending.push(resolve);
        }),
    );
    const onUsage = vi.fn();
    const poller = createQuotaPoller(fetchMock, 60_000, onUsage);

    poller.start();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    poller.stop();
    for (const resolve of pending) resolve(makeUsage());
    await act(async () => {});
    expect(onUsage).not.toHaveBeenCalled();
  });
});