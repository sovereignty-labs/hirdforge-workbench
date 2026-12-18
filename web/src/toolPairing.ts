// The ONE canonical tool-line pairing helper (Wave 2A / P1-10a).
//
// tool_start / tool_end frames pair by `call_id` into the live tool-line shape
// the transcript renders (the durable log carries the same payloads as the WS
// frames). App.tsx, AutotileGrid.tsx, and TomteWorkspace.tsx all read the same
// pairing rules; this module is the source of truth so a fix to one path can
// never drift away from the others.
//
// Contract (kept from the single-stream path):
//   - a line with an empty `call_id` is dropped (unpairable, never guessed);
//   - `decision_id` on the start frame links the line to its approval record;
//   - `unrouted` sticks: either frame flagging it marks the whole line;
//   - `auto_review` (Wave 2B) is carried from EITHER frame onto the line and
//     onto its `end` — dropping it here would silently unchip auto-reviewed
//     tool calls in the tiled transcript.
import type { ToolLine } from "./liveState";
import type { ToolEvidence } from "./events";
import { buildModeHash, isWorkbenchMode, type WorkbenchMode } from "./modes";

/** A durable tool log frame, as it arrives on the wire and from the store. */
export interface ToolLineFrameLike {
  kind: "tool_start" | "tool_end";
  payload: Record<string, unknown>;
}

/** The minimum a turn has to expose for pairing. */
export interface TurnToolLinesLike {
  tool_lines: ToolLineFrameLike[];
}

/** Auto-review metadata (Wave 2B): a plain object only, on either frame. */
function autoReviewOf(
  payload: Record<string, unknown>,
): Record<string, unknown> | undefined {
  const v = payload.auto_review;
  return v && typeof v === "object" && !Array.isArray(v)
    ? (v as Record<string, unknown>)
    : undefined;
}

/**
 * Pair a turn's tool frames into the live tool-line shape, in start order.
 * Pure: no store, no DOM, no clock.
 */
export function pairToolLines(turn: TurnToolLinesLike): ToolLine[] {
  const byId = new Map<string, ToolLine>();
  for (const l of turn.tool_lines) {
    const p = l.payload as Record<string, unknown>;
    const cid = String(p.call_id ?? "");
    if (cid === "") {
      continue;
    }
    if (l.kind === "tool_start") {
      const autoReview = autoReviewOf(p);
      byId.set(cid, {
        call_id: cid,
        tool: String(p.tool ?? ""),
        args_excerpt: String(p.args_excerpt ?? ""),
        ...(p.decision_id ? { decision_id: String(p.decision_id) } : {}),
        ...(autoReview ? { auto_review: autoReview } : {}),
      });
      continue;
    }
    const t: ToolLine = byId.get(cid) ?? {
      call_id: cid,
      tool: String(p.tool ?? ""),
      args_excerpt: "",
    };
    const unrouted = p.unrouted === true;
    const autoReview = autoReviewOf(p);
    t.unrouted = t.unrouted === true || unrouted;
    if (t.auto_review === undefined && autoReview !== undefined) {
      t.auto_review = autoReview;
    }
    const resultExcerpt =
      typeof p.result_excerpt === "string" && p.result_excerpt !== ""
        ? p.result_excerpt
        : undefined;
    t.end = {
      ok: Boolean(p.ok),
      duration_ms: Number(p.duration_ms ?? 0),
      ...(resultExcerpt !== undefined ? { result_excerpt: resultExcerpt } : {}),
      evidence: (p.evidence ?? {}) as ToolEvidence,
      ...(unrouted ? { unrouted: true } : {}),
      ...(autoReview ? { auto_review: autoReview } : {}),
    };
    byId.set(cid, t);
  }
  return [...byId.values()];
}

// --- The command bar's dispatch router (Wave 2A peer-review fix, PR #156) ----
// The palette emits two id-bearing actions beyond the shell verbs:
// `open-chat:<id>` and `open-tomte:<id>` (Chat and Tomte rows jump straight to
// the entity). Parsing and hash-building live here — pure, tested — so the
// App-side handler can never silently no-op a row the palette offered.

/** The prefix the palette uses for a chat row. */
export const PALETTE_OPEN_CHAT_PREFIX = "open-chat:";
/** The prefix the palette uses for a Tomte row. */
export const PALETTE_OPEN_TOMTE_PREFIX = "open-tomte:";

/**
 * Parse a palette action id into a dispatch descriptor.
 *
 *   - "mode-<m>"           -> { mode }           (the shell switch verbs)
 *   - "open-chat:<id>"     -> { mode: "chat", threadId }
 *   - "open-tomte:<id>"    -> { mode: "tomte", tomteId }
 *   - anything else        -> null (a plain shell verb id the App handles
 *                                    itself, or an id this router ignores)
 */
export interface PaletteRoute {
  mode: WorkbenchMode;
  /** Set for open-chat rows; the chat thread to select. */
  threadId?: string;
  /** Set for open-tomte rows; the Tomte to select. */
  tomteId?: string;
}

export function parsePaletteRoute(actionId: string): PaletteRoute | null {
  if (actionId.startsWith(PALETTE_OPEN_CHAT_PREFIX)) {
    const id = actionId.slice(PALETTE_OPEN_CHAT_PREFIX.length).trim();
    return id === "" ? null : { mode: "chat", threadId: id };
  }
  if (actionId.startsWith(PALETTE_OPEN_TOMTE_PREFIX)) {
    const id = actionId.slice(PALETTE_OPEN_TOMTE_PREFIX.length).trim();
    return id === "" ? null : { mode: "tomte", tomteId: id };
  }
  if (actionId.startsWith("mode-")) {
    const m = actionId.slice("mode-".length);
    return isWorkbenchMode(m) ? { mode: m } : null;
  }
  return null;
}

/**
 * The URL hash a parsed route navigates to. Mirrors App's switchMode hash
 * contract exactly, so a chat or Tomte row lands on that exact entity.
 */
export function paletteRouteHash(route: PaletteRoute): string {
  switch (route.mode) {
    case "chat":
      return buildModeHash("chat", { threadId: route.threadId ?? null });
    case "tomte":
      return buildModeHash("tomte", { tomteId: route.tomteId ?? null });
    case "projects":
      return buildModeHash("projects");
    case "design":
      return buildModeHash("design");
  }
}

export interface PaletteActionHandlers {
  switchMode: (
    mode: WorkbenchMode,
    opts?: { threadId?: string | null; tomteId?: string | null },
  ) => void;
  openNewThread: () => void;
  createNewChat: () => void;
  openNewTomte: () => void;
  toggleTheme: () => void;
  openSettings: () => void;
  openGit: () => void;
  openPrs: () => void;
}

/**
 * Pure dispatcher for every command palette action id.
 * Picking "new-chat" switches to Chat mode and immediately invokes the same
 * new-chat creation handler as the "+ New chat" button so the user lands
 * directly in a fresh chat with the composer ready.
 */
export function dispatchPaletteAction(
  actionId: string,
  handlers: PaletteActionHandlers,
): void {
  switch (actionId) {
    case "mode-projects":
    case "mode-chat":
    case "mode-design":
    case "mode-tomte":
      handlers.switchMode(actionId.slice("mode-".length) as WorkbenchMode);
      break;
    case "new-thread":
      handlers.openNewThread();
      break;
    case "new-chat":
      handlers.switchMode("chat");
      handlers.createNewChat();
      break;
    case "new-tomte":
      handlers.openNewTomte();
      break;
    case "toggle-theme":
      handlers.toggleTheme();
      break;
    case "open-settings":
      handlers.openSettings();
      break;
    case "open-git":
      handlers.openGit();
      break;
    case "open-prs":
      handlers.openPrs();
      break;
    default: {
      const route = parsePaletteRoute(actionId);
      if (route === null) break;
      handlers.switchMode(route.mode, {
        ...(route.threadId !== undefined ? { threadId: route.threadId } : {}),
        ...(route.tomteId !== undefined ? { tomteId: route.tomteId } : {}),
      });
      break;
    }
  }
}

export default pairToolLines;
