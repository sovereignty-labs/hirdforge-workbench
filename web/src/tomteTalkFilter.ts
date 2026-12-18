// Pure Talk vs Autonomous Log classification for Tomte threads.
// Zero DOM or Node-fs dependencies — safe for pure-Node Vitest and browser bundles.

import type { MessageOrigin, MessageView } from "./api";
import type { TomteJournalEntry } from "./modesApi";

export const TOMTE_ROUND_PREFIX = "Begin your round.";
export const PR_WAKE_PREFIX = "[PR Monitor Wake]";
export const SUBAGENT_WAKE_PREFIX = "[Subagent Wake]";

function isKnownOrigin(v: unknown): v is MessageOrigin {
  return (
    v === "operator" ||
    v === "round" ||
    v === "pr_wake" ||
    v === "subagent_wake" ||
    v === "loop"
  );
}

/**
 * Determine a message's origin. Deterministic text prefixes take precedence
 * over missing/fallback metadata so old transcripts and test fixtures stay
 * accurate even when the server field is omitted.
 */
export function messageOrigin(
  m: Pick<MessageView, "text"> & { origin?: MessageOrigin | string },
): MessageOrigin {
  const trimmed = (m.text ?? "").trimStart();
  if (trimmed.startsWith(PR_WAKE_PREFIX)) return "pr_wake";
  if (trimmed.startsWith(SUBAGENT_WAKE_PREFIX)) return "subagent_wake";
  if (trimmed.startsWith(TOMTE_ROUND_PREFIX)) return "round";
  if (isKnownOrigin(m.origin)) return m.origin;
  return "operator";
}

/**
 * Determine a journal entry's origin so operator-only direct chat turns can
 * be hidden from Autonomous Log while scheduled/round/loop/PR-wake/escalation
 * activity stays visible.
 */
export function journalEntryOrigin(
  entry: Pick<TomteJournalEntry, "kind" | "title" | "origin">,
): MessageOrigin {
  if (entry.kind === "loop") return "loop";
  if (entry.kind === "schedule") return "round";
  const trimmed = (entry.title ?? "").trimStart();
  if (trimmed.startsWith(PR_WAKE_PREFIX)) return "pr_wake";
  if (trimmed.startsWith(SUBAGENT_WAKE_PREFIX)) return "subagent_wake";
  if (trimmed.startsWith(TOMTE_ROUND_PREFIX)) return "round";
  if (isKnownOrigin(entry.origin)) return entry.origin;
  return "operator";
}

function compareTimestamp(a: string, b: string): number {
  const ta = Date.parse(a);
  const tb = Date.parse(b);
  if (Number.isFinite(ta) && Number.isFinite(tb)) {
    return ta - tb;
  }
  return a < b ? -1 : a > b ? 1 : 0;
}

/**
 * Split a Tomte's backing-thread messages into direct operator chat (`talk`)
 * and autonomous activity (`log`).
 *
 * Per-message rules (parity with server `lastUserOriginByTurn`; handles both
 * operator steering into a running round and PR wakes queuing into an operator
 * turn):
 *  - User message -> `talk` iff `messageOrigin(m) === "operator"`, else `log`.
 *  - Assistant message -> follows the most recent preceding user message in
 *    its turn (`created_at <= reply.created_at`, or earlier index on equal
 *    timestamps): `talk` iff that user message's origin is `"operator"`, else
 *    `log`. If a turn has no user messages at all, falls back to
 *    `messageOrigin(reply) === "operator"`.
 */
export function splitTalk<
  T extends Pick<MessageView, "id" | "turn_id" | "role" | "text" | "created_at" | "origin">,
>(messages: readonly T[]): { talk: T[]; log: T[] } {
  const turnUsers = new Map<
    string,
    Array<{ createdAt: string; index: number; origin: MessageOrigin }>
  >();

  for (let i = 0; i < messages.length; i += 1) {
    const m = messages[i];
    if (m.role !== "user") continue;
    const list = turnUsers.get(m.turn_id) ?? [];
    list.push({ createdAt: m.created_at, index: i, origin: messageOrigin(m) });
    turnUsers.set(m.turn_id, list);
  }

  const talk: T[] = [];
  const log: T[] = [];

  for (let i = 0; i < messages.length; i += 1) {
    const m = messages[i];
    if (m.role === "user") {
      if (messageOrigin(m) === "operator") {
        talk.push(m);
      } else {
        log.push(m);
      }
      continue;
    }

    const users = turnUsers.get(m.turn_id);
    if (users === undefined || users.length === 0) {
      if (messageOrigin(m) === "operator") {
        talk.push(m);
      } else {
        log.push(m);
      }
      continue;
    }

    let latestPreceding: { createdAt: string; index: number; origin: MessageOrigin } | null = null;
    for (const u of users) {
      const cmp = compareTimestamp(u.createdAt, m.created_at);
      if (cmp > 0 || (cmp === 0 && u.index >= i)) continue;
      if (latestPreceding === null) {
        latestPreceding = u;
      } else {
        const prevCmp = compareTimestamp(latestPreceding.createdAt, u.createdAt);
        if (prevCmp < 0 || (prevCmp === 0 && u.index > latestPreceding.index)) {
          latestPreceding = u;
        }
      }
    }

    if (latestPreceding !== null && latestPreceding.origin === "operator") {
      talk.push(m);
    } else {
      log.push(m);
    }
  }

  return { talk, log };
}

// --- Autonomous Log outcome-first helpers -----------------------------------
// Pure, DOM-free text shaping so the Log cards lead with the round's outcome
// (not the identical "Begin your round…" cron prompt) in any Vitest env.

/** True when `text` is the repetitive autonomous-round trigger prompt. */
export function isRoundPrompt(text: string): boolean {
  return (text ?? "").trimStart().startsWith(TOMTE_ROUND_PREFIX);
}

// Inline markdown syntax stripped before display (fences are line-shaped and
// handled by the line cleanup below).
const INLINE_MD_RE =
  /`([^`]*)`|!\[([^\]]*)\]\([^)]*\)|\[([^\]]+)\]\([^)]*\)|\*\*([^*]+)\*\*|__([^_]+)__|\*([^*]+)\*|_([^_]+)_|~~([^~]+)~~/g;

function stripInlineMarkdown(text: string): string {
  return (text ?? "")
    .replace(INLINE_MD_RE, (_full, code, imgAlt, linkText, b1, b2, i1, i2, s) =>
      code ?? imgAlt ?? linkText ?? b1 ?? b2 ?? i1 ?? i2 ?? s ?? "",
    )
    .replace(/`([^`]*)`/g, "$1");
}

/**
 * Collapse a raw outcome string into one crisp display line: markdown stripped,
 * newlines/bullets/labels flattened, whitespace collapsed, capped at `max`
 * chars (never cut mid-word when truncating).
 */
export function stripMarkdownLine(text: string, max = 240): string {
  let out = stripInlineMarkdown(text ?? "");
  out = out
    .replace(/```[^\n]*\n?[\s\S]*?```/g, " ") // fenced blocks
    .replace(/^\s{0,3}#{1,6}\s*/gm, "") // ATX headings
    .replace(/^\s{0,3}>\s?/gm, "") // blockquotes
    .replace(/^[ \t]*(?:[-*+•]|\d+[.)])[ \t]+/gm, "") // list bullets
    .replace(/^[ \t]*(?:Outcome|Summary|Result|Report)\s*[:—-]\s*/im, "") // label prefixes
    .replace(/\s*\n\s*/g, " ")
    .replace(/[ \t]{2,}/g, " ")
    .trim();
  if (out.length > max) {
    const cut = out.slice(0, max);
    const space = cut.lastIndexOf(" ");
    out = (space > max * 0.6 ? cut.slice(0, space) : cut) + "…";
  }
  return out.trim();
}

/**
 * Promote the first crisp outcome line/sentence of `outcome` (markdown stripped)
 * to the card headline. Returns null when the outcome is empty, is only the
 * repetitive trigger prompt, or holds nothing but noise — callers then keep
 * their existing title.
 */
export function extractLogHeadline(
  outcome: string | null | undefined,
  prompt?: string | null,
): string | null {
  const raw = stripMarkdownLine(outcome ?? "");
  if (raw === "") return null;
  if (isRoundPrompt(raw)) return null;
  // A round prompt restated verbatim is not an outcome.
  const promptTrim = stripMarkdownLine(prompt ?? "").toLowerCase();
  if (promptTrim !== "" && raw.toLowerCase() === promptTrim) return null;
  // Promote the first crisp sentence (falling back to the flattened line).
  const sentenceMatch = raw.match(/^.{1,160}?[.!?](?=\s|$)/);
  const head = sentenceMatch !== null ? sentenceMatch[0] : (raw.split(". ")[0] ?? raw);
  if (head.trim() === "") return null;
  // Sentence-case the first char for a calm headline rhythm.
  const first = head.charAt(0);
  const cased =
    first >= "a" && first <= "z"
      ? first.toUpperCase() + head.slice(1)
      : head;
  return cased.length > 0 ? cased : null;
}

/**
 * Deduplicate the status chip and the evidence chip on a journal card: when the
 * evidence chip merely restates the status (e.g. status "finished" + evidence
 * "done"/"finished") the evidence chip is dropped so exactly one clear status
 * badge remains. Returns null for chips that add mechanical evidence (exit
 * codes, loop counters) or are empty.
 */
export function dedupeJournalStatusChips(
  status: string | null | undefined,
  evidence: string | null | undefined,
): string | null {
  const ev = (evidence ?? "").trim();
  if (ev === "") return null;
  const st = (status ?? "").trim().toLowerCase();
  const aliases: Record<string, string[]> = {
    finished: ["done", "ok", "finished", "completed", "complete"],
    done: ["done", "ok", "finished", "completed", "complete"],
    completed: ["done", "ok", "finished", "completed", "complete"],
    complete: ["done", "ok", "finished", "completed", "complete"],
    ok: ["ok", "done", "finished", "completed", "complete"],
    passed: ["passed", "pass", "ok"],
    stopped: ["stopped", "stopping"],
    cancelled: ["cancelled", "canceled"],
    running: ["running"],
  };
  if (Object.hasOwn(aliases, st) && aliases[st].includes(ev.toLowerCase())) {
    return null; // pure restatement of the status — drop the chip
  }
  return ev;
}

/**
 * Build compact Stage-tile preview lines for a Tomte.
 * Prefers direct Talk messages (no "Begin your round." boilerplate); if Talk
 * is empty, falls back to the latest assistant round reply styled with
 * `kind: "round"`.
 */
export function buildTomteTilePreview(
  messages: readonly Pick<MessageView, "id" | "turn_id" | "role" | "text" | "created_at" | "origin">[],
  limit = 3,
): Array<{ id: string; role: string; text: string; kind: string }> {
  if (messages.length === 0) return [];
  const { talk, log } = splitTalk(messages);
  if (talk.length > 0) {
    return talk.slice(-limit).map((m) => ({
      id: m.id,
      role: m.role,
      text: m.text,
      kind: m.role,
    }));
  }
  const latestRoundAssistant = [...log].reverse().find((m) => m.role === "assistant");
  if (!latestRoundAssistant) return [];
  return [
    {
      id: latestRoundAssistant.id,
      role: "round",
      text: latestRoundAssistant.text,
      kind: "round",
    },
  ];
}
