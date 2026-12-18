// Antigravity live quota readout — wire types and pure helpers.
//
// Mirrors GET /api/v1/harnesses/antigravity/usage. Everything here is pure so
// it can be unit tested without a DOM, and shared by the AntigravityQuota
// component and (in Wave 2) the header wiring.

export interface AntigravityUsageBucket {
  id: string;
  name: string;
  description?: string;
  window: string; // e.g. "5h" | "weekly"
  remaining_fraction: number; // 0..1
  reset_time?: string; // RFC3339; epoch "1970-01-01T00:00:00Z" means full/ready
}

export interface AntigravityUsageGroup {
  name: string;
  description?: string;
  buckets: AntigravityUsageBucket[];
}

export interface AntigravityUsage {
  available: boolean;
  signed_in: boolean;
  fetched_at: string;
  stale: boolean;
  error?: string;
  description?: string;
  groups: AntigravityUsageGroup[];
}

export interface AntigravityHeaderSummary {
  fiveHour: number | null;
  weekly: number | null;
  worstFraction: number | null;
  label: string;
}

/** Clamp a 0..1 remaining fraction to an integer percent 0..100. */
export function clampPercent(fraction: number): number {
  if (!Number.isFinite(fraction)) return 0;
  const clamped = Math.min(1, Math.max(0, fraction));
  return Math.round(clamped * 100);
}

/** Calm tone tiers: >= 0.5 good, >= 0.2 warn, otherwise crit. */
export function quotaTone(fraction: number): "good" | "warn" | "crit" {
  if (fraction >= 0.5) return "good";
  if (fraction >= 0.2) return "warn";
  return "crit";
}

function isFiveHourBucket(bucket: AntigravityUsageBucket): boolean {
  return bucket.window === "5h" || bucket.id.endsWith("-5h");
}

function isWeeklyBucket(bucket: AntigravityUsageBucket): boolean {
  return bucket.window === "weekly" || bucket.id.endsWith("-weekly");
}

/**
 * True when the reset time is empty, unparseable, or at/below the Unix epoch —
 * e.g. "1970-01-01T00:00:00Z" or a numeric timestamp <= 0. Those mean "no
 * pending reset" (full / ready) rather than a real countdown target.
 */
export function isEpochResetTime(resetTime?: string): boolean {
  if (!resetTime || !resetTime.trim()) return true;
  // Bare numeric timestamps ("0", "-1000", "1735689600") first: Date.parse
  // would otherwise misread "0" as the year 2000.
  const numeric = Number(resetTime);
  if (Number.isFinite(numeric)) return numeric <= 0;
  const ms = Date.parse(resetTime);
  if (Number.isNaN(ms)) return true; // unparseable — treat as no reset info
  return new Date(ms).getUTCFullYear() <= 1970;
}

/**
 * Calm human reset countdown. Epoch/invalid resets read "Full / Ready";
 * past targets read "Refreshing soon"; otherwise "Resets in 5d 1h",
 * "Resets in 2h 30m", "Resets in 45m", or "Resets in <1m".
 */
export function formatResetCountdown(resetTime?: string, nowMs?: number): string {
  if (isEpochResetTime(resetTime)) return "Full / Ready";
  const targetMs = Date.parse(resetTime as string);
  const now = nowMs ?? Date.now();
  if (Number.isNaN(targetMs) || targetMs <= now) return "Refreshing soon";
  const diffMinutes = Math.floor((targetMs - now) / 60_000);
  if (diffMinutes < 1) return "Resets in <1m";
  const days = Math.floor(diffMinutes / 1440);
  const hours = Math.floor((diffMinutes % 1440) / 60);
  const minutes = diffMinutes % 60;
  if (days > 0) return `Resets in ${days}d ${hours}h`;
  if (hours > 0) return `Resets in ${hours}h ${minutes}m`;
  return `Resets in ${minutes}m`;
}

/**
 * Compact header summary: prefers the Gemini group (falling back to the first
 * group with buckets) and its 5h + weekly buckets, e.g. "AGY 82% · 81%".
 */
export function pickHeaderSummary(groups: AntigravityUsageGroup[]): AntigravityHeaderSummary {
  const summary: AntigravityHeaderSummary = {
    fiveHour: null,
    weekly: null,
    worstFraction: null,
    label: "AGY",
  };
  if (!Array.isArray(groups) || groups.length === 0) return summary;

  const gemini = groups.find((g) => /gemini/i.test(g.name ?? ""));
  const group = gemini ?? groups.find((g) => Array.isArray(g.buckets) && g.buckets.length > 0);
  if (!group || !Array.isArray(group.buckets)) return summary;

  const fiveHour = group.buckets.find(isFiveHourBucket);
  const weekly = group.buckets.find(isWeeklyBucket);
  if (fiveHour) summary.fiveHour = clampPercent(fiveHour.remaining_fraction);
  if (weekly) summary.weekly = clampPercent(weekly.remaining_fraction);

  const pool = fiveHour || weekly ? [fiveHour, weekly].filter(Boolean) : group.buckets;
  const fractions = pool
    .map((b) => b!.remaining_fraction)
    .filter((f) => Number.isFinite(f));
  if (fractions.length > 0) summary.worstFraction = Math.min(...fractions);

  if (summary.fiveHour !== null && summary.weekly !== null) {
    summary.label = `AGY ${summary.fiveHour}% · ${summary.weekly}%`;
  } else if (summary.fiveHour !== null) {
    summary.label = `AGY ${summary.fiveHour}%`;
  } else if (summary.weekly !== null) {
    summary.label = `AGY ${summary.weekly}%`;
  }
  return summary;
}

/** Stable sort putting the 5h bucket before the weekly bucket. */
export function sortBuckets(buckets: AntigravityUsageBucket[]): AntigravityUsageBucket[] {
  const rank = (b: AntigravityUsageBucket): number =>
    isFiveHourBucket(b) ? 0 : isWeeklyBucket(b) ? 1 : 2;
  return buckets
    .map((bucket, index) => ({ bucket, index }))
    .sort((a, b) => rank(a.bucket) - rank(b.bucket) || a.index - b.index)
    .map((entry) => entry.bucket);
}