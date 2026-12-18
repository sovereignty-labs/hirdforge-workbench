// Pure wake detection + one-line summary shaping for automated wake prompts
// (subagent completion wakes, PR monitor wakes, and scheduled round/loop
// wakes). Zero DOM or Node-fs dependencies — safe for pure-Node Vitest and
// the browser bundle. The WakeFold React component (ToolLines.tsx) renders
// these summaries as a quiet 1-line collapsed row instead of a giant user box.

import type { MessageOrigin } from "./api";

export const SUBAGENT_WAKE_PREFIX = "[Subagent Wake]";
export const PR_WAKE_PREFIX = "[PR Monitor Wake]";
export const ROUND_PROMPT_PREFIX = "Begin your round.";

/** Wake origins — the origins whose user messages must never render as a
 *  full user bubble in a transcript. */
export const WAKE_ORIGINS: readonly MessageOrigin[] = [
  "subagent_wake",
  "pr_wake",
  "round",
  "loop",
];

export type WakeStatus =
  | "finished"
  | "held"
  | "error"
  | "stopped"
  | "question"
  | "merged"
  | "closed"
  | "checks_passed"
  | "checks_failed"
  | "commented"
  | "conflict"
  | "updated"
  | "scheduled"
  | "loop_run"
  | "unknown";

export interface WakeInfo {
  kind: "subagent_wake" | "pr_wake" | "round" | "loop";
  /** Crisp single line for the collapsed toggle button. */
  summary: string;
  /** Subtle status dot class from the existing palette (`null` = none). */
  dotClass: string | null;
  /** One-line status label shown beside the summary, or null. */
  statusLabel: string | null;
  /** Short excerpt after the status colon, or null. */
  excerpt: string | null;
}

/** True when `origin` names an automated wake (never an operator prompt). */
export function isWakeOrigin(origin: unknown): origin is MessageOrigin {
  return WAKE_ORIGINS.includes(origin as MessageOrigin);
}

/**
 * Detect a wake message deterministically from `origin` or — the precedence
 * rule matching the server's read-time classification — a text prefix.
 * Returns null for operator prompts.
 */
export function detectWake(
  text: string,
  origin?: unknown,
): WakeInfo | null {
  const trimmed = (text ?? "").trimStart();
  if (trimmed.startsWith(SUBAGENT_WAKE_PREFIX)) {
    return subagentWakeInfo(trimmed.slice(SUBAGENT_WAKE_PREFIX.length).trim());
  }
  if (trimmed.startsWith(PR_WAKE_PREFIX)) {
    return prWakeInfo(trimmed.slice(PR_WAKE_PREFIX.length).trim());
  }
  if (trimmed.startsWith(ROUND_PROMPT_PREFIX)) {
    return roundWakeInfo(trimmed.slice(ROUND_PROMPT_PREFIX.length).trim());
  }
  if (origin === "subagent_wake") return subagentWakeInfo("");
  if (origin === "pr_wake") return prWakeInfo("");
  if (origin === "round") return roundWakeInfo("");
  if (origin === "loop") return loopWakeInfo("");
  return null;
}

// --- status shaping ---------------------------------------------------------

function dot(status: WakeStatus): string | null {
  switch (status) {
    case "finished":
    case "merged":
    case "checks_passed":
      return "dot-good";
    case "error":
    case "checks_failed":
    case "closed":
    case "conflict":
      return "dot-crit";
    case "held":
    case "question":
    case "stopped":
    case "commented":
      return "dot-warn";
    default:
      return "dot-idle";
  }
}

const STATUS_LABELS: Record<WakeStatus, string | null> = {
  finished: null,
  held: "held awaiting operator approval",
  error: "error",
  stopped: "stopped",
  question: "waiting on a question",
  merged: "merged",
  closed: "closed",
  checks_passed: "checks passed",
  checks_failed: "checks failed",
  commented: "new comments",
  conflict: "merge conflict",
  updated: null,
  scheduled: null,
  loop_run: null,
  unknown: null,
};

/** Flatten an excerpt to one crisp line (newlines/whitespace collapsed). */
export function flattenLine(text: string, max = 160): string {
  const out = (text ?? "").replace(/\s*\n\s*/g, " ").replace(/\s{2,}/g, " ").trim();
  if (out.length <= max) return out;
  const cut = out.slice(0, max);
  const space = cut.lastIndexOf(" ");
  return (space > max * 0.6 ? cut.slice(0, space) : cut) + "…";
}

// --- subagent wakes ----------------------------------------------------------

// [Subagent Wake] Child thread <id> ("<title>", model=<model>, branch=<branch>) <status>:
// <excerpt>
// Statuses seen on the wire: finished | stopped | error (turn-end wakes),
// "is held awaiting operator approval (decision d_…)" and
// "is waiting on a question:".
const SUBAGENT_HEADER_RE =
  /^Child thread (\S+) \("([\s\S]*)", model=([^,\s)]+), branch=(\S*)\) ([^\n]*)/;

const SUBAGENT_STATUS_RE =
  /^(?:is )?(finished|stopped|error|failed|done|completed)\b/i;

// The verb shown in a subagent summary line ("Subagent <verb> · Title").
function statusVerb(status: WakeStatus): string {
  switch (status) {
    case "finished":
      return "finished";
    case "held":
      return "held";
    case "error":
      return "errored";
    case "stopped":
      return "stopped";
    case "question":
      return "waiting";
    default:
      return "wake";
  }
}

export function subagentWakeInfo(rest: string): WakeInfo {
  const headerMatch = rest.match(SUBAGENT_HEADER_RE);
  let summary = "Subagent wake";
  let status: WakeStatus = "unknown";
  let excerpt: string | null = null;
  if (headerMatch !== null) {
    const [, childId, title, model, , tail] = headerMatch;
    summary = `Subagent finished · ${title} (${model})`;
    if (/^is held awaiting operator approval/i.test(tail)) {
      status = "held";
    } else if (/^is waiting on a question/i.test(tail)) {
      status = "question";
    } else {
      const statusMatch = tail.match(SUBAGENT_STATUS_RE);
      if (statusMatch !== null) {
        const word = statusMatch[1].toLowerCase();
        status =
          word === "finished" || word === "done" || word === "completed"
            ? "finished"
            : word === "stopped"
              ? "stopped"
              : "error";
      }
    }
    // The excerpt is everything after the header line's colon.
    const afterHeader = rest.slice(headerMatch[0].length);
    const colon = afterHeader.indexOf(":");
    const body = colon >= 0 ? afterHeader.slice(colon + 1) : afterHeader;
    const flat = flattenLine(body);
    if (flat !== "" && flat !== "(no assistant output recorded)") {
      excerpt = flat;
    }
    if (title !== "" && model !== "") {
      summary = `Subagent ${statusVerb(status)} · ${title} (${model})`;
    } else {
      summary = `Subagent wake · ${childId}`;
    }
  }
  return {
    kind: "subagent_wake",
    summary,
    dotClass: dot(status),
    statusLabel: STATUS_LABELS[status],
    excerpt,
  };
}

// --- PR monitor wakes --------------------------------------------------------

// [PR Monitor Wake] Pull request #<n> (<url>) updated:
// PR #<n> (<url>) — triggers: pr_merged, checks_finished, ...
// ... CI combined status: success|failure ...
const PR_NUMBER_RE = /Pull request #(\d+)/;

export function prWakeInfo(rest: string): WakeInfo {
  const numMatch = rest.match(PR_NUMBER_RE);
  const num = numMatch !== null ? numMatch[1] : null;
  const prLabel = num !== null ? `PR #${num}` : "PR update";
  const summary = `${prLabel} updated`;

  const triggersMatch = rest.match(/triggers:\s*([^\n]+)/i);
  const triggers =
    triggersMatch !== null
      ? triggersMatch[1].toLowerCase().split(",").map((t) => t.trim())
      : [];
  const ciMatch = rest.match(/CI combined status:\s*([^\n(]+)/i);
  const ci = ciMatch !== null ? ciMatch[1].trim().toLowerCase() : "";

  let status: WakeStatus = "updated";
  if (triggers.includes("pr_merged") || /\bmerged=true\b/i.test(rest)) {
    status = "merged";
  } else if (triggers.includes("pr_closed")) {
    status = "closed";
  } else if (triggers.includes("conflict_detected")) {
    status = "conflict";
  } else if (triggers.includes("checks_finished") || ci !== "") {
    status =
      ci === "failure" || ci === "failed" || ci === "error"
        ? "checks_failed"
        : ci === "success" || ci === "passed" || ci === "ok"
          ? "checks_passed"
          : "updated";
  } else if (triggers.includes("comment_added")) {
    status = "commented";
  }
  const label = STATUS_LABELS[status];
  return {
    kind: "pr_wake",
    summary: label !== null ? `${prLabel} · ${label}` : summary,
    dotClass: dot(status),
    statusLabel: label,
    excerpt: null,
  };
}

// --- round / loop wakes --------------------------------------------------------

export function roundWakeInfo(rest: string): WakeInfo {
  const excerpt = flattenLine(rest);
  return {
    kind: "round",
    summary: "Scheduled round",
    dotClass: "dot-idle",
    statusLabel: null,
    excerpt: excerpt !== "" ? excerpt : null,
  };
}

export function loopWakeInfo(_rest: string): WakeInfo {
  return {
    kind: "loop",
    summary: "Loop run",
    dotClass: "dot-idle",
    statusLabel: null,
    excerpt: null,
  };
}