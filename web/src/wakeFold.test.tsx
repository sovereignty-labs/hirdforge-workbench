// Vitest unit tests for wakeFold.ts (pure wake detection + 1-line summaries)
// and the WakeFold component's collapsed-by-default markup contract.
//
// The repo runs Vitest in the node environment (no jsdom installed), so
// component behavior is exercised by calling the function component directly
// and invoking its element props (matching TomteWorkspace.test.tsx), with
// renderToStaticMarkup for the default-collapsed markup contract.

import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { MessageView } from "./api";
import type { ChronoMessageRow } from "./composerUx";
import { TurnUserRow } from "./TranscriptTurn";
import {
  detectWake,
  flattenLine,
  isWakeOrigin,
  loopWakeInfo,
  prWakeInfo,
  roundWakeInfo,
  SUBAGENT_WAKE_PREFIX,
  PR_WAKE_PREFIX,
  ROUND_PROMPT_PREFIX,
} from "./wakeFold";
import { WakeFold, WakeFoldRow } from "./ToolLines";

describe("wakeFold — isWakeOrigin", () => {
  it("accepts exactly the four wake origins", () => {
    expect(isWakeOrigin("subagent_wake")).toBe(true);
    expect(isWakeOrigin("pr_wake")).toBe(true);
    expect(isWakeOrigin("round")).toBe(true);
    expect(isWakeOrigin("loop")).toBe(true);
    expect(isWakeOrigin("operator")).toBe(false);
    expect(isWakeOrigin(undefined)).toBe(false);
    expect(isWakeOrigin(null)).toBe(false);
  });
});

describe("wakeFold — detectWake by origin", () => {
  it("classifies wake origins even with generic text", () => {
    expect(detectWake("Check the build", "subagent_wake")?.kind).toBe("subagent_wake");
    expect(detectWake("CI updated", "pr_wake")?.kind).toBe("pr_wake");
    expect(detectWake("Custom prompt", "round")?.kind).toBe("round");
    expect(detectWake("Iteration 2", "loop")?.kind).toBe("loop");
  });

  it("returns null for operator prompts", () => {
    expect(detectWake("please run the tests")).toBeNull();
    expect(detectWake("hello", "operator")).toBeNull();
  });
});

describe("wakeFold — detectWake by text prefix", () => {
  it("detects subagent wakes with a prefix even without an origin tag", () => {
    const wake = detectWake(
      '[Subagent Wake] Child thread t_123 ("Title here", model=cyber1, branch=feat/x) finished:\nAll tests green',
    );
    expect(wake?.kind).toBe("subagent_wake");
    expect(wake?.summary).toBe('Subagent finished · Title here (cyber1)');
    expect(wake?.dotClass).toBe("dot-good");
    expect(wake?.excerpt).toBe("All tests green");
  });

  it("handles held-awaiting-approval with a warn dot", () => {
    const wake = detectWake(
      '[Subagent Wake] Child thread t_9 ("Deploy", model=gpu-node, branch=main) is held awaiting operator approval (decision d_5): push to prod',
    );
    expect(wake?.kind).toBe("subagent_wake");
    expect(wake?.dotClass).toBe("dot-warn");
    expect(wake?.statusLabel).toBe("held awaiting operator approval");
  });

  it("handles waiting-on-question with a warn dot", () => {
    const wake = detectWake(
      '[Subagent Wake] Child thread t_9 ("Ask", model=gpu-node, branch=main) is waiting on a question:',
    );
    expect(wake?.dotClass).toBe("dot-warn");
    expect(wake?.statusLabel).toBe("waiting on a question");
  });

  it("handles error and stopped statuses", () => {
    const err = detectWake(
      '[Subagent Wake] Child thread t_9 ("Crash", model=qwen4, branch=main) error:\nboom',
    );
    expect(err?.dotClass).toBe("dot-crit");
    expect(err?.statusLabel).toBe("error");
    expect(err?.excerpt).toBe("boom");
    const stopped = detectWake(
      '[Subagent Wake] Child thread t_9 ("Cancel", model=qwen4, branch=main) stopped by operator',
    );
    expect(stopped?.dotClass).toBe("dot-warn");
    expect(stopped?.statusLabel).toBe("stopped");
  });

  it("detects PR wakes with a prefix", () => {
    const wake = detectWake(
      "[PR Monitor Wake] Pull request #199 (https://git.example.com/o/r/pulls/199) updated:\nPR #199 (https://git.example.com/o/r/pulls/199) — triggers: pr_merged, checks_finished\nCI combined status: success",
    );
    expect(wake?.kind).toBe("pr_wake");
    expect(wake?.summary).toBe("PR #199 · merged");
    expect(wake?.dotClass).toBe("dot-good");
  });

  it("falls back to PR #N updated with no triggers", () => {
    const wake = detectWake("[PR Monitor Wake] Pull request #42 (https://x/42) updated:\nPR #42 — force push");
    expect(wake?.summary).toBe("PR #42 updated");
    expect(wake?.dotClass).toBe("dot-idle");
  });

  it("detects Begin your round. as a scheduled round", () => {
    const wake = detectWake("Begin your round. Patrol the nodes.");
    expect(wake?.kind).toBe("round");
    expect(wake?.summary).toBe("Scheduled round");
    expect(wake?.excerpt).toBe("Patrol the nodes.");
  });

  it("prefix detection wins over a conflicting origin tag", () => {
    const wake = detectWake("[Subagent Wake] Child thread t_9 finished", "operator");
    expect(wake?.kind).toBe("subagent_wake");
  });

  it("tolerates leading whitespace and empty text", () => {
    expect(detectWake(`  ${SUBAGENT_WAKE_PREFIX} Child thread t_1 ("X", model=m, branch=b) finished`)?.kind).toBe("subagent_wake");
    expect(detectWake(`   ${PR_WAKE_PREFIX} Pull request #3 updated`)?.kind).toBe("pr_wake");
    expect(detectWake(ROUND_PROMPT_PREFIX)).toEqual(roundWakeInfo(""));
    expect(detectWake("")).toBeNull();
  });
});

describe("wakeFold — prWakeInfo trigger mapping", () => {
  it("maps checks_finished success to checks passed", () => {
    const wake = prWakeInfo("Pull request #7 updated:\ntriggers: checks_finished\nCI combined status: success");
    expect(wake.summary).toBe("PR #7 · checks passed");
    expect(wake.dotClass).toBe("dot-good");
  });

  it("maps checks_finished failure to checks failed", () => {
    const wake = prWakeInfo("Pull request #7 updated:\ntriggers: checks_finished\nCI combined status: failure");
    expect(wake.summary).toBe("PR #7 · checks failed");
    expect(wake.dotClass).toBe("dot-crit");
  });

  it("maps comment_added to new comments", () => {
    const wake = prWakeInfo("Pull request #7 updated:\ntriggers: comment_added");
    expect(wake.summary).toBe("PR #7 · new comments");
    expect(wake.dotClass).toBe("dot-warn");
  });

  it("maps conflict_detected to merge conflict", () => {
    const wake = prWakeInfo("Pull request #7 updated:\ntriggers: conflict_detected");
    expect(wake.summary).toBe("PR #7 · merge conflict");
    expect(wake.dotClass).toBe("dot-crit");
  });

  it("maps pr_closed to closed", () => {
    const wake = prWakeInfo("Pull request #7 updated:\ntriggers: pr_closed");
    expect(wake.summary).toBe("PR #7 · closed");
    expect(wake.dotClass).toBe("dot-crit");
  });

  it("falls back cleanly with no number", () => {
    const wake = prWakeInfo("something weird");
    expect(wake.summary).toBe("PR update updated");
  });
});

describe("wakeFold — round/loop info", () => {
  it("roundWakeInfo keeps an excerpt only for non-generic prompts", () => {
    expect(roundWakeInfo("").excerpt).toBeNull();
    expect(roundWakeInfo("Audit disk").excerpt).toBe("Audit disk");
  });

  it("loopWakeInfo is a bare Loop run row", () => {
    const wake = loopWakeInfo("");
    expect(wake.summary).toBe("Loop run");
    expect(wake.dotClass).toBe("dot-idle");
    expect(wake.excerpt).toBeNull();
  });
});

describe("wakeFold — flattenLine", () => {
  it("collapses newlines and truncates long lines", () => {
    expect(flattenLine("a\n\nb   c")).toBe("a b c");
    const long = flattenLine("x".repeat(300));
    expect(long.length).toBeLessThanOrEqual(161);
    expect(long.endsWith("…")).toBe(true);
  });
});

describe("WakeFold component — collapsed-by-default contract", () => {
  const wakeText =
    '[Subagent Wake] Child thread t_123 ("Title here", model=cyber1, branch=feat/x) finished:\nAll tests green';

  it("renders one collapsed tool-fold row with summary, dot, and no expanded body", () => {
    const html = renderToStaticMarkup(<WakeFold text={wakeText} />);
    expect(html).toContain("tool-fold wake-fold");
    expect(html).toContain('data-wake-kind');
    expect(html).toContain('data-wake-open="closed"');
    expect(html).toContain("Subagent finished · Title here (cyber1)");
    expect(html).toContain("dot-good");
    expect(html).toContain("All tests green"); // 1-line excerpt on the toggle
    expect(html).not.toContain("thought-body"); // collapsed: no payload body
    expect(html).not.toContain("msg-user"); // never a user bubble
    expect(html).not.toContain("All tests\n"); // payload text not dumped raw
  });

  it("renders null for non-wake operator text", () => {
    expect(renderToStaticMarkup(<WakeFold text="hello there" />)).toBe("");
  });

  it("renders a PR wake row with the crisp PR summary", () => {
    const html = renderToStaticMarkup(
      <WakeFold text="[PR Monitor Wake] Pull request #199 (u) updated:\ntriggers: pr_merged" />,
    );
    expect(html).toContain("PR #199 · merged");
    expect(html).toContain('data-wake-kind="pr_wake"');
  });

  it("renders round and loop wakes from origin alone", () => {
    expect(renderToStaticMarkup(<WakeFold text="Custom prompt" origin="round" />)).toContain(
      "Scheduled round",
    );
    expect(renderToStaticMarkup(<WakeFold text="Iteration 2" origin="loop" />)).toContain(
      "Loop run",
    );
  });

  it("WakeFoldRow renders the expanded payload body when open, none when collapsed", () => {
    const opened = renderToStaticMarkup(
      <WakeFoldRow text={wakeText} open onToggle={() => {}} />,
    );
    expect(opened).toContain('data-wake-open="open"');
    expect(opened).toContain("thought-body wake-body");
    expect(opened).toContain("All tests green");
    expect(opened).toContain('aria-expanded="true"');

    const closed = renderToStaticMarkup(
      <WakeFoldRow text={wakeText} open={false} onToggle={() => {}} />,
    );
    expect(closed).toContain('data-wake-open="closed"');
    expect(closed).toContain('aria-expanded="false"');
    expect(closed).not.toContain("thought-body");
    expect(closed).not.toContain("[Subagent Wake]"); // raw payload never dumped collapsed
  });
});


// --- TurnUserRow: clean steer rendering + wake folding in TranscriptTurn ----

function userMsg(overrides: Partial<MessageView> & { id: string; text: string }): MessageView {
  return {
    turn_id: "u_1",
    role: "user",
    created_at: "2026-12-07T10:00:00Z",
    attachments: null,
    ...overrides,
  };
}

describe("TurnUserRow — clean unboxed steer rendering", () => {
  it("renders a steered operator message as a plain .msg.msg-user with no badge and no amber class", () => {
    const row = { kind: "user", message: userMsg({ id: "m1", text: "skip node-3 today" }) } as ChronoMessageRow;
    const html = renderToStaticMarkup(<TurnUserRow row={row} steered />);
    expect(html).toContain("msg msg-user");
    // Telemetry attributes preserved for chronological placement assertions:
    expect(html).toContain('data-msg-steered="true"');
    expect(html).toContain('data-msg-role="user"');
    // No ugly label, no amber box class:
    expect(html).not.toContain("data-steer-badge");
    expect(html).toContain("skip node-3 today");
    expect(html).not.toContain("msg-user-steered");
  });

  it("renders a wake as a WakeFold, never a user bubble, keeping steer telemetry attrs", () => {
    const wakeText = `${SUBAGENT_WAKE_PREFIX} Child thread t_9 ("Patrol", model=cyber1, branch=main) finished:\nok`;
    const row = {
      kind: "user",
      message: userMsg({ id: "m2", text: wakeText, origin: "subagent_wake" }),
    } as ChronoMessageRow;
    const html = renderToStaticMarkup(<TurnUserRow row={row} steered />);
    expect(html).toContain("tool-fold wake-fold");
    expect(html).toContain('data-wake-kind="subagent_wake"');
    expect(html).toContain('data-msg-role="wake"');
    expect(html).toContain('data-msg-steered="true"');
    expect(html).not.toContain("msg-user");
    expect(html).not.toContain("[Subagent Wake]");
  });

  it("renders a non-steered normal message identically (no steer data attrs)", () => {
    const row = { kind: "user", message: userMsg({ id: "m3", text: "hello" }) } as ChronoMessageRow;
    const html = renderToStaticMarkup(<TurnUserRow row={row} steered={false} />);
    expect(html).toContain("msg msg-user");
    expect(html).not.toContain("data-msg-steered");
    expect(html).not.toContain("data-turn-steer");
    expect(html).toContain("hello");
  });
});
