// Antigravity live quota readout: a calm, compact header button plus an
// accessible popover listing every harness group's 5h/weekly remaining quota.
//
// Styling lands in theme.css (Wave 2) via the semantic .agy-quota-* classes
// using --surface, --surface-2, --line, --text, --text-2, --text-3, --good,
// --warn, --crit and --shadow-pop tokens.

import { useCallback, useEffect, useRef, useState } from "react";
import {
  clampPercent,
  formatResetCountdown,
  pickHeaderSummary,
  quotaTone,
  sortBuckets,
  type AntigravityUsage,
  type AntigravityUsageBucket,
} from "./antigravityUsage";

const DEFAULT_POLL_INTERVAL_MS = 180_000; // 3 minutes

/**
 * Quiet background poller: fetches once on start, then every `pollIntervalMs`
 * while the tab is visible (or when there is no document at all, e.g. SSR).
 * Network failures are swallowed; the last good usage stays on screen.
 * Exported for DOM-free unit testing.
 */
export interface QuotaPoller {
  start: () => void;
  stop: () => void;
}

export function createQuotaPoller(
  fetchUsage: (refresh?: boolean) => Promise<AntigravityUsage>,
  pollIntervalMs: number,
  onUsage: (usage: AntigravityUsage) => void,
): QuotaPoller {
  let timer: number | null = null;
  let stopped = false;

  const poll = (): void => {
    fetchUsage(false)
      .then((next) => {
        if (!stopped) onUsage(next);
      })
      .catch(() => {
        // Swallow quietly: keep showing the last good usage (if any).
      });
  };

  return {
    start: () => {
      stopped = false;
      poll();
      timer = window.setInterval(() => {
        if (typeof document === "undefined" || document.visibilityState !== "hidden") {
          poll();
        }
      }, pollIntervalMs);
    },
    stop: () => {
      stopped = true;
      if (timer !== null) {
        window.clearInterval(timer);
        timer = null;
      }
    },
  };
}

export interface AntigravityQuotaProps {
  fetchUsage: (refresh?: boolean) => Promise<AntigravityUsage>;
  pollIntervalMs?: number; // default 180_000 (3 minutes)
  initialUsage?: AntigravityUsage | null; // optional, handy for SSR/tests
  initialOpen?: boolean; // optional, handy for tests
  nowMs?: number; // optional clock override for deterministic tests
}

function bucketLabel(bucket: AntigravityUsageBucket): string {
  if (bucket.window === "5h" || bucket.id.endsWith("-5h")) return "5h";
  if (bucket.window === "weekly" || bucket.id.endsWith("-weekly")) return "Weekly";
  return bucket.name || bucket.id || bucket.window;
}

function useQuotaPolling(
  fetchUsage: (refresh?: boolean) => Promise<AntigravityUsage>,
  pollIntervalMs: number,
  initialUsage: AntigravityUsage | null | undefined,
): [AntigravityUsage | null, boolean, () => void] {
  const [usage, setUsage] = useState<AntigravityUsage | null>(initialUsage ?? null);
  const [refreshing, setRefreshing] = useState(false);
  const fetchRef = useRef(fetchUsage);
  fetchRef.current = fetchUsage;

  const hadInitialUsage = initialUsage !== undefined && initialUsage !== null;

  useEffect(() => {
    if (hadInitialUsage) return undefined;
    const poller = createQuotaPoller(
      (refresh) => fetchRef.current(refresh),
      pollIntervalMs,
      setUsage,
    );
    poller.start();
    return () => poller.stop();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const refresh = useCallback(() => {
    setRefreshing(true);
    fetchRef
      .current(true)
      .then((next) => {
        setUsage(next);
      })
      .catch(() => {
        // Swallow quietly: keep showing the last good usage (if any).
      })
      .finally(() => {
        setRefreshing(false);
      });
  }, []);

  return [usage, refreshing, refresh];
}

export function AntigravityQuota({
  fetchUsage,
  pollIntervalMs = DEFAULT_POLL_INTERVAL_MS,
  initialUsage = null,
  initialOpen = false,
  nowMs,
}: AntigravityQuotaProps) {
  const [usage, refreshing, refresh] = useQuotaPolling(
    fetchUsage,
    pollIntervalMs,
    initialUsage,
  );
  const [open, setOpen] = useState(initialOpen);
  const rootRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    if (!open || typeof document === "undefined") return undefined;

    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") setOpen(false);
    };
    const onMouseDown = (event: MouseEvent) => {
      const root = rootRef.current;
      if (root && event.target instanceof Node && !root.contains(event.target)) {
        setOpen(false);
      }
    };

    document.addEventListener("keydown", onKeyDown);
    document.addEventListener("mousedown", onMouseDown);
    return () => {
      document.removeEventListener("keydown", onKeyDown);
      document.removeEventListener("mousedown", onMouseDown);
    };
  }, [open]);

  if (!usage || !usage.available || !usage.signed_in) {
    return null;
  }

  const summary = pickHeaderSummary(usage.groups ?? []);
  const tone =
    summary.worstFraction === null ? "good" : quotaTone(summary.worstFraction);

  return (
    <div className="agy-quota-root" ref={rootRef} data-agy-quota-root>
      <button
        type="button"
        className="btn btn-quiet agy-quota-btn"
        data-agy-quota-btn
        aria-expanded={open}
        aria-haspopup="dialog"
        onClick={() => setOpen((prev) => !prev)}
        title="Antigravity quota"
      >
        <span className={`dot agy-quota-dot-${tone}`} aria-hidden="true" />
        <span className="mono agy-quota-label">{summary.label}</span>
        {usage.stale ? (
          <span className="agy-quota-stale-dot" title="Stale — last successful fetch" aria-hidden="true">
            ·
          </span>
        ) : null}
      </button>
      {open ? (
        <div
          className="agy-quota-pop"
          role="dialog"
          aria-label="Antigravity quota"
          data-agy-quota-popover
        >
          <div className="agy-quota-pop-head">
            <span className="agy-quota-title">Antigravity Quota</span>
            {usage.stale ? (
              <span className="agy-quota-stale" data-agy-quota-stale title={usage.fetched_at}>
                stale
              </span>
            ) : null}
            <button
              type="button"
              className="btn btn-quiet agy-quota-refresh"
              data-agy-quota-refresh
              disabled={refreshing}
              onClick={() => refresh()}
            >
              {refreshing ? "Refreshing…" : "Refresh"}
            </button>
          </div>
          {usage.description ? (
            <div className="agy-quota-desc">{usage.description}</div>
          ) : null}
          {(usage.groups ?? []).map((group, groupIndex) => (
            <div className="agy-quota-group" key={group.name || groupIndex}>
              <div
                className="agy-quota-group-name"
                title={group.description || undefined}
              >
                {group.name}
              </div>
              {group.description ? (
                <div className="agy-quota-group-desc">{group.description}</div>
              ) : null}
              {sortBuckets(group.buckets ?? []).map((bucket, bucketIndex) => {
                const pct = clampPercent(bucket.remaining_fraction);
                const bucketTone = quotaTone(bucket.remaining_fraction);
                return (
                  <div className="agy-quota-row" key={bucket.id || bucketIndex}>
                    <div className="agy-quota-row-head">
                      <span className="agy-quota-bucket">{bucketLabel(bucket)}</span>
                      <span className="mono agy-quota-pct">{pct}%</span>
                    </div>
                    <div
                      className="agy-quota-bar"
                      role="progressbar"
                      aria-valuenow={pct}
                      aria-valuemin={0}
                      aria-valuemax={100}
                      aria-label={`${group.name} ${bucketLabel(bucket)} remaining`}
                    >
                      <span
                        className={`agy-quota-fill agy-quota-tone-${bucketTone}`}
                        style={{ width: `${pct}%` }}
                      />
                    </div>
                    <div className="agy-quota-reset">
                      {formatResetCountdown(bucket.reset_time, nowMs)}
                    </div>
                  </div>
                );
              })}
            </div>
          ))}
          {usage.stale && usage.error ? (
            <div className="agy-quota-footer" data-agy-quota-error>
              Showing the last good read; {usage.error}
            </div>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

export default AntigravityQuota;