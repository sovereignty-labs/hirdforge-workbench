import { describe, expect, it } from "vitest";
import type { MessageView } from "./api";
import {
  PR_WAKE_PREFIX,
  SUBAGENT_WAKE_PREFIX,
  TOMTE_ROUND_PREFIX,
  buildTomteTilePreview,
  journalEntryOrigin,
  messageOrigin,
  splitTalk,
} from "./tomteTalkFilter";

function msg(overrides: Partial<MessageView> & { id: string; role: "user" | "assistant"; text: string }): MessageView {
  return {
    turn_id: "u_1",
    attachments: null,
    created_at: "2026-12-07T10:00:00Z",
    ...overrides,
  };
}

describe("tomteTalkFilter — messageOrigin", () => {
  it("gives deterministic prefix precedence over missing or operator origin", () => {
    expect(messageOrigin({ text: `${PR_WAKE_PREFIX} PR #7 updated` })).toBe("pr_wake");
    expect(messageOrigin({ text: `  ${PR_WAKE_PREFIX} PR #7`, origin: "operator" })).toBe("pr_wake");
    expect(messageOrigin({ text: `${TOMTE_ROUND_PREFIX} Audit read-only.` })).toBe("round");
    expect(messageOrigin({ text: `${TOMTE_ROUND_PREFIX} Check build.`, origin: "operator" })).toBe("round");
  });

  it("honors server-tagged origin for custom-prompt rounds and loop runs", () => {
    expect(messageOrigin({ text: "Check nightly backups", origin: "round" })).toBe("round");
    expect(messageOrigin({ text: "Verify iteration 2", origin: "loop" })).toBe("loop");
    expect(messageOrigin({ text: "Hey Chuck, status?", origin: "operator" })).toBe("operator");
    expect(messageOrigin({ text: "Hey Chuck, status?" })).toBe("operator");
  });

  it("classifies subagent wakes deterministically", () => {
    expect(
      messageOrigin({ text: `${SUBAGENT_WAKE_PREFIX} Child thread t_9 finished: ok` }),
    ).toBe("subagent_wake");
    expect(
      messageOrigin({
        text: `${SUBAGENT_WAKE_PREFIX} Child thread t_9 stopped`,
        origin: "operator",
      }),
    ).toBe("subagent_wake");
    expect(
      messageOrigin({ text: "Child thread t_9 finished", origin: "subagent_wake" }),
    ).toBe("subagent_wake");
    // Prefix precedence: PR wake prefix wins over a subagent origin tag.
    expect(
      messageOrigin({
        text: `[PR Monitor Wake] PR #3 updated`,
        origin: "subagent_wake",
      }),
    ).toBe("pr_wake");
  });
});

describe("tomteTalkFilter — journalEntryOrigin", () => {
  it("classifies loop, schedule, prefix, and server-origin entries", () => {
    expect(journalEntryOrigin({ kind: "loop", title: "verify-fix" })).toBe("loop");
    expect(journalEntryOrigin({ kind: "schedule", title: "scheduled round" })).toBe("round");
    expect(journalEntryOrigin({ kind: "turn", title: "Begin your round. Audit." })).toBe("round");
    expect(journalEntryOrigin({ kind: "turn", title: "[PR Monitor Wake] PR #5" })).toBe("pr_wake");
    expect(journalEntryOrigin({ kind: "turn", title: "[Subagent Wake] Child thread t_9 finished" })).toBe("subagent_wake");
    expect(journalEntryOrigin({ kind: "turn", title: "Subagent wake", origin: "subagent_wake" })).toBe("subagent_wake");
    expect(journalEntryOrigin({ kind: "turn", title: "Custom round", origin: "round" })).toBe("round");
    expect(journalEntryOrigin({ kind: "turn", title: "Hey Chuck", origin: "operator" })).toBe("operator");
  });
});

describe("tomteTalkFilter — splitTalk", () => {
  it("separates autonomous rounds and PR wakes from operator chat", () => {
    const messages: MessageView[] = [
      msg({ id: "m1", turn_id: "u_round", role: "user", text: "Begin your round. Audit.", created_at: "2026-12-07T10:00:00Z", origin: "round" }),
      msg({ id: "m2", turn_id: "u_round", role: "assistant", text: "All checks green.", created_at: "2026-12-07T10:00:05Z", origin: "round" }),
      msg({ id: "m3", turn_id: "u_wake", role: "user", text: "[PR Monitor Wake] CI passed", created_at: "2026-12-07T10:01:00Z", origin: "pr_wake" }),
      msg({ id: "m4", turn_id: "u_wake", role: "assistant", text: "Noted CI green.", created_at: "2026-12-07T10:01:05Z", origin: "pr_wake" }),
      msg({ id: "m5", turn_id: "u_chat", role: "user", text: "Hey Chuck, how is disk usage?", created_at: "2026-12-07T10:02:00Z", origin: "operator" }),
      msg({ id: "m6", turn_id: "u_chat", role: "assistant", text: "Disk usage is 41%.", created_at: "2026-12-07T10:02:03Z", origin: "operator" }),
      msg({
        id: "m7",
        turn_id: "u_sub",
        role: "user",
        text: `[Subagent Wake] Child thread t_9 ("Patrol", model=cyber1, branch=main) finished:\nAll green`,
        created_at: "2026-12-07T10:03:00Z",
      }),
      msg({ id: "m8", turn_id: "u_sub", role: "assistant", text: "Noted.", created_at: "2026-12-07T10:03:05Z" }),
    ];
    const { talk, log } = splitTalk(messages);
    expect(talk.map((m) => m.id)).toEqual(["m5", "m6"]);
    expect(log.map((m) => m.id)).toEqual(["m1", "m2", "m3", "m4", "m7", "m8"]);
  });

  it("handles operator steering into a running round cleanly", () => {
    const messages: MessageView[] = [
      msg({ id: "m1", turn_id: "u_steer", role: "user", text: "Begin your round. Patrol.", created_at: "2026-12-07T10:00:00Z", origin: "round" }),
      msg({ id: "m2", turn_id: "u_steer", role: "assistant", text: "Starting patrol...", created_at: "2026-12-07T10:00:02Z", origin: "round" }),
      msg({ id: "m3", turn_id: "u_steer", role: "user", text: "Skip node-3 today", created_at: "2026-12-07T10:00:05Z", origin: "operator" }),
      msg({ id: "m4", turn_id: "u_steer", role: "assistant", text: "Got it, skipping node-3.", created_at: "2026-12-07T10:00:08Z", origin: "operator" }),
    ];
    const { talk, log } = splitTalk(messages);
    expect(talk.map((m) => m.id)).toEqual(["m3", "m4"]);
    expect(log.map((m) => m.id)).toEqual(["m1", "m2"]);
  });

  it("routes a PR wake steered into an operator turn (and its reply) to log", () => {
    const messages: MessageView[] = [
      msg({ id: "m1", turn_id: "u_mix", role: "user", text: "Hey Chuck, check deploy", created_at: "2026-12-07T10:00:00Z", origin: "operator" }),
      msg({ id: "m2", turn_id: "u_mix", role: "assistant", text: "Checking deploy now.", created_at: "2026-12-07T10:00:02Z", origin: "operator" }),
      msg({ id: "m3", turn_id: "u_mix", role: "user", text: "[PR Monitor Wake] PR #141 checks failed", created_at: "2026-12-07T10:00:05Z", origin: "pr_wake" }),
      msg({ id: "m4", turn_id: "u_mix", role: "assistant", text: "Inspecting PR #141 CI logs.", created_at: "2026-12-07T10:00:08Z", origin: "pr_wake" }),
    ];
    const { talk, log } = splitTalk(messages);
    expect(talk.map((m) => m.id)).toEqual(["m1", "m2"]);
    expect(log.map((m) => m.id)).toEqual(["m3", "m4"]);
  });
});

describe("tomteTalkFilter — buildTomteTilePreview", () => {
  it("drops round boilerplate and prefers Talk lines with accurate role kinds", () => {
    const messages: MessageView[] = [
      msg({ id: "m1", turn_id: "u_r", role: "user", text: "Begin your round. Audit.", created_at: "2026-12-07T10:00:00Z" }),
      msg({ id: "m2", turn_id: "u_r", role: "assistant", text: "Round complete.", created_at: "2026-12-07T10:00:02Z" }),
      msg({ id: "m3", turn_id: "u_c", role: "user", text: "Quick ping", created_at: "2026-12-07T10:01:00Z" }),
      msg({ id: "m4", turn_id: "u_c", role: "assistant", text: "Pong!", created_at: "2026-12-07T10:01:02Z" }),
    ];
    expect(buildTomteTilePreview(messages, 3)).toEqual([
      { id: "m3", role: "user", text: "Quick ping", kind: "user" },
      { id: "m4", role: "assistant", text: "Pong!", kind: "assistant" },
    ]);
  });

  it("falls back to the latest assistant round reply styled with kind='round' when Talk is empty", () => {
    const messages: MessageView[] = [
      msg({ id: "m1", turn_id: "u_r", role: "user", text: "Begin your round. Audit.", created_at: "2026-12-07T10:00:00Z" }),
      msg({ id: "m2", turn_id: "u_r", role: "assistant", text: "Patrol green: 0 alerts.", created_at: "2026-12-07T10:00:02Z" }),
    ];
    expect(buildTomteTilePreview(messages, 3)).toEqual([
      { id: "m2", role: "round", text: "Patrol green: 0 alerts.", kind: "round" },
    ]);
  });
});
