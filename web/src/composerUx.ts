// Chronological steer segmentation (Stage F), pure so Vitest covers it in
// plain Node (no jsdom).
//
// Two rules live here:
//
//  1. Live stream: when a steer lands mid-turn, the assistant text/tools
//     produced BEFORE the steer are a completed "pre-steer" segment. The
//     steer bubble renders below it (with a `steered` badge) and the
//     post-steer text streams below the bubble.
//
//  2. Persisted turns: a turn whose messages interleave user steers must
//     render in chronological message order (assistant pre-steer → user
//     steer → assistant post-steer), never grouped as all-users-above-
//     all-assistants.

export interface SteerCheckpoint {
  /** The assistant text captured before the steer landed. */
  text: string;
  /** The thought captured before the steer landed. */
  thought: string;
  /** How many tools had been started before the steer landed. */
  toolCount: number;
  /** Wall clock of the steer (ISO or ms), for display ordering only. */
  at: string;
}

/** The live tail slice a checkpoint can be snapshotted from. */
export interface SteerSnapshotSource {
  text: string;
  thought: string;
  tools: unknown[];
}

/** Snapshot the pre-steer segment at steer time. */
export function snapshotSteerCheckpoint(
  src: SteerSnapshotSource,
  at: string,
): SteerCheckpoint {
  return {
    text: src.text,
    thought: src.thought,
    toolCount: src.tools.length,
    at,
  };
}

export interface SteerSegment<T> {
  steered: boolean;
  items: T[];
}

/**
 * Split an ordered item list at steer checkpoints. `isSteer(item)` marks
 * the checkpoint items (Kit's steer bubbles); every non-steer item before
 * checkpoint k belongs to segment k and is rendered above it, everything
 * after the last checkpoint lands in the trailing (post-steer) segment.
 */
export function partitionSteerSegments<T>(
  items: T[],
  isSteer: (item: T) => boolean,
): SteerSegment<T>[] {
  const segments: SteerSegment<T>[] = [{ steered: false, items: [] }];
  for (const item of items) {
    if (isSteer(item)) {
      segments.push({ steered: true, items: [item] });
    } else {
      segments[segments.length - 1].items.push(item);
    }
  }
  return segments;
}

/** Chronologically ordered message rows for one persisted turn. */
export type ChronoMessageRow =
  | { kind: "user"; message: MessageLike }
  | { kind: "assistant"; message: MessageLike };

interface MessageLike {
  id: string;
  role: "user" | "assistant";
  created_at: string;
  text?: string;
}

/**
 * Order one turn's messages chronologically (assistant pre-steer → user
 * steer → assistant post-steer) instead of the old grouping that hoisted
 * every user message above every assistant message. Messages are sorted by
 * created_at with the original array order as a stable tie-break, so an
 * unchanged single-speaker turn comes back identical.
 */
export function partitionTurnMessages<T extends MessageLike>(
  messages: T[],
): ChronoMessageRow[] {
  const indexed = messages.map((message, i) => ({ message, i }));
  indexed.sort((a, b) => {
    const ta = Date.parse(a.message.created_at);
    const tb = Date.parse(b.message.created_at);
    if (Number.isFinite(ta) && Number.isFinite(tb) && ta !== tb) return ta - tb;
    return a.i - b.i;
  });
  return indexed.map(({ message }) =>
    message.role === "user"
      ? ({ kind: "user", message } as ChronoMessageRow)
      : ({ kind: "assistant", message } as ChronoMessageRow),
  );
}

/** True when a turn interleaved user messages after its first assistant
 * message — i.e. a steer (or any follow-up) landed mid-turn. */
export function turnHasMidTurnSteer<T extends MessageLike>(
  messages: T[],
): boolean {
  let seenAssistant = false;
  for (const m of partitionTurnMessages(messages)) {
    if (m.kind === "assistant") seenAssistant = true;
    else if (seenAssistant) return true;
  }
  return false;
}