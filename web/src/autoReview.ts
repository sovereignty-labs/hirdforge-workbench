export type AutoReviewMeta = Record<string, unknown>;

export interface AutoReviewDisplay {
  badge: string;
  detail?: string;
  trigger?: string;
}

const TRIGGER_KEYS = [
  "trigger",
  "escalationTrigger",
  "escalation_trigger",
  "verdict",
  "decision",
  "action",
  "status",
  "category",
  "policy",
] as const;

const DETAIL_KEYS = [
  "reason",
  "note",
  "message",
  "summary",
  "explanation",
  "description",
  "detail",
  "details",
] as const;

const TRIGGER_CAP = 48;
const DETAIL_CAP = 240;

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

/** A field counts as meaningful unless it is null, undefined, or a blank string. */
function isMeaningful(value: unknown): boolean {
  if (value === null || value === undefined) return false;
  if (typeof value === "string") return value.trim().length > 0;
  return true;
}

function isPrimitive(value: unknown): value is string | number | boolean {
  return (
    typeof value === "string" ||
    typeof value === "number" ||
    typeof value === "boolean"
  );
}

/** Trim, collapse runs of whitespace, and cap with an ellipsis (result length <= cap). */
function clean(value: string, cap: number): string {
  const s = value.replace(/\s+/g, " ").trim();
  if (s.length <= cap) return s;
  return s.slice(0, cap - 1).trimEnd() + "\u2026";
}

/**
 * Shapes an auto-review metadata blob into something the UI can show.
 * Returns null when the meta is null, undefined, not a plain object, or
 * carries no non-empty meaningful fields at all.
 */
export function formatAutoReview(
  meta: AutoReviewMeta | null | undefined,
): AutoReviewDisplay | null {
  if (!isPlainObject(meta)) return null;
  if (Object.keys(meta).length === 0) return null;
  if (!Object.values(meta).some(isMeaningful)) return null;

  let trigger: string | undefined;
  let triggerKey: string | undefined;
  for (const key of TRIGGER_KEYS) {
    const value = meta[key];
    if (typeof value === "string" && value.trim().length > 0) {
      trigger = clean(value, TRIGGER_CAP);
      triggerKey = key;
      break;
    }
  }

  let detail: string | undefined;
  for (const key of DETAIL_KEYS) {
    const value = meta[key];
    if (typeof value === "string" && value.trim().length > 0) {
      detail = clean(value, DETAIL_CAP);
      break;
    }
  }

  if (detail === undefined) {
    const pairs = Object.entries(meta)
      .filter(
        ([key, value]) =>
          key !== triggerKey && isPrimitive(value) && isMeaningful(value),
      )
      .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
      .map(([key, value]) => `${key}=${value}`);
    if (pairs.length > 0) {
      detail = clean(pairs.join(" \u00b7 "), DETAIL_CAP);
    }
  }

  const badge = trigger ? `auto-review \u00b7 ${trigger}` : "auto-review";
  if (detail === undefined) {
    if (trigger === undefined) return null;
    return { badge, trigger };
  }
  return {
    badge,
    detail,
    ...(trigger ? { trigger } : {}),
  };
}
