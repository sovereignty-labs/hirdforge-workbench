// Composer send-key semantics (Stage F), shared by App's Composer and
// ChatWorkspace so the two can never drift:
//
//   idle:    plain Enter sends (or Shift+Enter newlines), as always.
//   running: plain Enter queues (the safe, editable, cancellable path —
//            an accidental pinky tap on Return must never fire a steer),
//            Alt/Ctrl/Cmd+Enter steers mid-turn.
//
// Pure functions only — no DOM — so Vitest runs them in plain Node.

export type SendModeArg = "steer" | "queue" | undefined;

export interface EnterKeyState {
  running: boolean;
  shiftKey?: boolean;
  altKey?: boolean;
  ctrlKey?: boolean;
  metaKey?: boolean;
  /** The user's send-key preference: Enter sends, or Mod+Enter sends. */
  sendKey: "enter" | "mod-enter";
}

export type EnterAction =
  | { kind: "none" }
  | { kind: "send" } // idle submit (attachments may ride along)
  | { kind: "queue" } // idle default while running
  | { kind: "steer" }; // explicit mid-turn steer

/**
 * What a plain/shift/alt/mod Enter keydown should do.
 *
 * - A steer always wins while running when Alt, Ctrl, or Cmd is held
 *   (and the key is not Shift+Enter, which stays a newline).
 * - While running, every other Enter that would send defaults to QUEUE.
 * - Idle respects the send-key preference: "enter" sends on Shift-free
 *   Enter; "mod-enter" sends only on Ctrl/Cmd+Enter.
 */
export function resolveEnterAction(st: EnterKeyState): EnterAction {
  const modifier = Boolean(st.altKey || st.ctrlKey || st.metaKey);
  if (st.running) {
    if (st.shiftKey) return { kind: "none" }; // newline
    if (modifier) return { kind: "steer" };
    return { kind: "queue" };
  }
  if (st.shiftKey) return { kind: "none" }; // newline
  if (st.sendKey === "mod-enter") {
    return st.ctrlKey || st.metaKey ? { kind: "send" } : { kind: "none" };
  }
  // Idle with the plain-Enter preference: a held Ctrl/Cmd+Enter still sends
  // (it never meant "steer" before a turn existed).
  return modifier ? { kind: "send" } : { kind: "send" };
}

/**
 * The mode a running-turn send rides with. Buttons and the keydown handler
 * both funnel through here: the plain primary action queues, and only an
 * explicit steer intent steers.
 */
export function resolveRunningSendMode(intent: SendModeArg): "steer" | "queue" {
  return intent === "steer" ? "steer" : "queue";
}

// --- voice-utterance sends (live-bug fix) ---------------------------------------
//
// Kit's live report (2026-06): interrupting a running turn with a hands-free
// voice utterance landed the SAME text as BOTH a normal queued input AND a
// steered mid-turn steer. Root cause: the voice path forwarded
// `onSend(text, [])` with NO mode, so the optimistic UI rendered a plain
// queue item while the server's POST /messages default (empty mode while a
// turn runs) steered it — one text, two surfaces, two instructions to the
// agent. The keyboard path never had this bug because it always passes an
// explicit mode. The fix is the same contract for voice: ALWAYS express the
// mode explicitly, and default a running send to the safe queue.

export interface VoiceSendMode {
  /** Explicit user intent wins: only a real steer request steers. */
  intent: SendModeArg;
  /** Is a turn running right now? */
  running: boolean;
}

/**
 * The mode a hands-free voice utterance should ride with.
 *
 * While a turn runs, a voice utterance steers mid-turn (the hands-free
 * contract: the user is talking TO the running agent) — but it ALWAYS rides
 * an explicitly expressed mode and NEVER `undefined` (which the server's
 * empty-mode default also steers, silently and unshown). An explicit steer
 * intent always wins. Idle sends ride with `undefined` so they start a
 * fresh turn.
 */
export function resolveVoiceSendMode(st: VoiceSendMode): SendModeArg {
  if (st.intent === "steer") return "steer";
  return st.running ? "steer" : undefined;
}