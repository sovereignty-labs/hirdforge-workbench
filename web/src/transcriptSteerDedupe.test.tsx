// Vitest tests for the steer double-echo dedupe (fix: duplicate user-input
// echo when steering a running turn).
//
// Root cause: the backend persists a steered message into SQLite (role user,
// same turn_id) AND emits turn.steered, which LiveTranscript renders live.
// TurnBlock rendered the persisted steer row too — every steer appeared twice
// while the turn ran. liveDuplicatedUserRowMask suppresses the persisted row
// ONLY while the turn is running and the live card actually holds that steer;
// finished turns and mid-turn reloads render everything (no lost messages).
//
// The repo runs Vitest in the node environment (no jsdom installed), so
// TurnBlock is exercised via renderToStaticMarkup (server rendering supports
// hooks), matching wakeFold.test.tsx's markup-contract style.

import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { MessageView, TurnView } from "./api";
import { liveDuplicatedUserRowMask, TurnBlock } from "./TranscriptTurn";

function msg(
  id: string,
  role: "user" | "assistant",
  text: string,
  turnId = "t1",
): MessageView {
  return {
    id,
    turn_id: turnId,
    role,
    text,
    attachments: null,
    created_at: `2026-01-01T00:00:0${role === "user" ? "1" : "2"}Z`,
  };
}

function turn(state: TurnView["state"]): TurnView {
  return {
    id: "t1",
    session_id: "s1",
    endpoint_id: "e1",
    model: "m",
    effort: null,
    access_mode: "standard",
    state,
    started_at: "2026-01-01T00:00:00Z",
    finished_at: null,
    tool_lines: [],
  };
}

// One user prompt, one assistant reply, one steered user prompt, one more
// assistant reply — chronological order.
const MESSAGES: MessageView[] = [
  msg("m1", "user", "initial prompt"),
  msg("m2", "assistant", "working on it"),
  msg("m3", "user", "steered follow-up"),
  msg("m4", "assistant", "ok, adjusted"),
];

/** Render TurnBlock and collect the data-msg ids of user-role rows. */
function renderTurnUserRows(
  state: TurnView["state"],
  liveSteerLines?: readonly string[],
  messages: MessageView[] = MESSAGES,
): string[] {
  const html = renderToStaticMarkup(
    <TurnBlock
      threadId="th1"
      turn={turn(state)}
      messages={messages}
      artifacts={[]}
      harnesses={null}
      isLatestTurn
      liveSteerLines={liveSteerLines}
      onDeleteArtifact={() => {}}
    />,
  );
  const ids: string[] = [];
  const re = /data-msg="([^"]+)" data-msg-role="user"/g;
  let match: RegExpExecArray | null;
  while ((match = re.exec(html)) !== null) ids.push(match[1]);
  return ids;
}

describe("liveDuplicatedUserRowMask — pure helper", () => {
  const rows = [
    { kind: "user", message: MESSAGES[0] },
    { kind: "assistant", message: MESSAGES[1] },
    { kind: "user", message: MESSAGES[2] },
    { kind: "assistant", message: MESSAGES[3] },
  ] as const;

  it("masks the persisted steer row while running with a live steer line", () => {
    const mask = liveDuplicatedUserRowMask("running", rows, [
      "steered follow-up",
    ]);
    expect(mask).toEqual([false, false, true, false]);
  });

  it("never masks the hoisted first user prompt", () => {
    const mask = liveDuplicatedUserRowMask("running", rows, ["initial prompt"]);
    expect(mask).toEqual([false, false, false, false]);
  });

  it("renders everything when no live steer lines (mid-turn reload)", () => {
    expect(liveDuplicatedUserRowMask("running", rows, [])).toEqual([
      false,
      false,
      false,
      false,
    ]);
    expect(liveDuplicatedUserRowMask("running", rows, undefined)).toEqual([
      false,
      false,
      false,
      false,
    ]);
  });

  it("renders everything when the turn is finished even with live lines", () => {
    expect(
      liveDuplicatedUserRowMask("finished", rows, ["steered follow-up"]),
    ).toEqual([false, false, false, false]);
  });

  it("multiset: two identical steered rows, one live line -> one masked", () => {
    const dupRows = [
      { kind: "user", message: MESSAGES[0] },
      { kind: "assistant", message: MESSAGES[1] },
      { kind: "user", message: msg("m3b", "user", "ok") },
      { kind: "user", message: msg("m3c", "user", "ok") },
    ] as const;
    const mask = liveDuplicatedUserRowMask("running", dupRows, ["ok"]);
    expect(mask).toEqual([false, false, true, false]);
  });

  it("multiset: two identical steered rows, two live lines -> both masked", () => {
    const dupRows = [
      { kind: "user", message: MESSAGES[0] },
      { kind: "assistant", message: MESSAGES[1] },
      { kind: "user", message: msg("m3b", "user", "ok") },
      { kind: "user", message: msg("m3c", "user", "ok") },
    ] as const;
    const mask = liveDuplicatedUserRowMask("running", dupRows, ["ok", "ok"]);
    expect(mask).toEqual([false, false, true, true]);
  });

  it("ignores blank live lines and matches after trimming", () => {
    const mask = liveDuplicatedUserRowMask(
      "running",
      rows,
      ["", "  steered follow-up  "],
    );
    expect(mask).toEqual([false, false, true, false]);
  });
});

describe("TurnBlock — steer dedupe rendering contract", () => {
  it("running + live steer line: steered row suppressed, initial prompt renders", () => {
    const ids = renderTurnUserRows("running", ["steered follow-up"]);
    expect(ids).toContain("m1"); // initial prompt always renders (hoisted)
    expect(ids).not.toContain("m3"); // steer lives in LiveTranscript, not here
  });

  it("running + empty live lines (mid-turn reload): steered row renders", () => {
    const ids = renderTurnUserRows("running", []);
    expect(ids).toContain("m1");
    expect(ids).toContain("m3"); // no lost message
  });

  it("finished turn: BOTH prompts render even with live lines present", () => {
    const ids = renderTurnUserRows("finished", ["steered follow-up"]);
    expect(ids).toContain("m1");
    expect(ids).toContain("m3"); // durable view owns the steer once finished
  });

  it("multiset: duplicate steer rows with one live line keep one row", () => {
    const messages: MessageView[] = [
      msg("m1", "user", "initial prompt"),
      msg("m2", "assistant", "working on it"),
      msg("m3b", "user", "ok"),
      msg("m3c", "user", "ok"),
    ];
    const ids = renderTurnUserRows("running", ["ok"], messages);
    expect(ids).toContain("m1");
    // Exactly one of the two identical steer rows survives (the other is
    // covered by the single live steer line).
    expect(ids.filter((id) => id === "m3b" || id === "m3c")).toHaveLength(1);
  });
});