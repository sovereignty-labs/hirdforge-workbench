// Vitest unit tests for the unified PR bar (ThreadPullsBar): one compact
// chip per linked PR carrying status, inline actions, Watch, AND unlink —
// with zero duplicate .pr-action-strip.
//
// The repo runs Vitest in the node environment (no jsdom), so markup
// assertions use react-dom/server's renderToStaticMarkup (matching
// hostExecElevated.test.tsx).

import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import type { ThreadPullRequest } from "./api";
import { QuestionCard, ThreadPullsBar } from "./OperatorPanels";
import {
  IDLE_PR_ACTION_STATE,
  type PrActionKind,
  type PrActionUiState,
} from "./prActions";

function makePull(overrides: Partial<ThreadPullRequest> = {}): ThreadPullRequest {
  return {
    id: "pr_1",
    thread_id: "t_1",
    repo_url: "https://git.example.org/o/r",
    number: 42,
    web_url: "https://git.example.org/o/r/pulls/42",
    title: "unified bar",
    head_ref: "feat/x",
    base_ref: "main",
    watch_state: "unwatched",
    pr_state: "open",
    merged: false,
    head_sha: "abc123",
    ci_state: "success",
    comment_count: 0,
    escalated: false,
    updated_at: "2026-12-05T12:00:00Z",
    ...overrides,
  };
}

function noopHandlers() {
  return {
    onActionClick: vi.fn<(prId: string, kind: PrActionKind) => void>(),
    onActionDisarm: vi.fn<(prId: string) => void>(),
    onActionNoteSubmit: vi.fn<(prId: string, note: string) => void>(),
    getState: (): PrActionUiState => IDLE_PR_ACTION_STATE,
  };
}

function baseProps(overrides: Partial<React.ComponentProps<typeof ThreadPullsBar>> = {}) {
  return {
    pulls: [],
    linkOpen: false,
    onCloseLink: () => {},
    onLink: async () => true,
    onUnlink: async () => {},
    onWatch: async () => {},
    onUnwatch: async () => {},
    ...overrides,
  };
}

describe("ThreadPullsBar — unified chip actions", () => {
  it("renders inline actions, watch, and unlink inside the same .pr-chip, with zero .pr-action-strip", () => {
    const pull = makePull();
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [pull],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );

    // One chip carries everything.
    expect(html).toContain('data-thread-pr="pr_1"');
    expect(html).toContain("pr-chip");
    // No duplicate giant strip anywhere.
    expect(html).not.toContain("pr-action-strip");
    expect(html).not.toContain("pr-action-row");
    expect(html).not.toContain("data-pr-action-strip");
    expect(html).not.toContain("View ↗");

    // Inline action buttons with the full data-attribute contract.
    expect(html).toContain('data-pr-action="approve"');
    expect(html).toContain('data-pr-action="request_changes"');
    expect(html).toContain('data-pr-action="merge"');
    expect(html).toContain('data-pr-action="close"');
    expect(html).toContain('data-pr-action-target="pr_1"');
    // Watch AND unlink on the same chip.
    expect(html).toContain('data-pr-watch="pr_1"');
    expect(html).toContain('data-pr-unlink="pr_1"');
    // The chip link opens the PR in the browser.
    expect(html).toContain('href="https://git.example.org/o/r/pulls/42"');
    expect(html).toContain('rel="noopener noreferrer"');
  });

  it("shows the armed confirm label and the cancel button when request_changes is armed", () => {
    const pull = makePull();
    const handlers = {
      ...noopHandlers(),
      getState: (): PrActionUiState => ({
        armed: "request_changes",
        busy: null,
        note: "",
      }),
    };
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [pull],
          onPullAction: async () => {},
          actionHandlers: handlers,
        })}
      />,
    );
    expect(html).toContain("Confirm request changes?");
    expect(html).toContain('data-pr-action-armed="true"');
    expect(html).toContain("data-pr-action-note");
    // The request-changes arm carries the note input, not the cancel button.
    expect(html).not.toContain('data-pr-action-cancel="pr_1"');
  });

  it("shows the cancel button for an armed merge (two-click confirm)", () => {
    const pull = makePull();
    const handlers = {
      ...noopHandlers(),
      getState: (): PrActionUiState => ({
        armed: "merge",
        busy: null,
        note: "",
      }),
    };
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [pull],
          onPullAction: async () => {},
          actionHandlers: handlers,
        })}
      />,
    );
    expect(html).toContain("Confirm merge?");
    expect(html).toContain('data-pr-action-cancel="pr_1"');
    expect(html).not.toContain("data-pr-action-note");
  });

  it("renders no inline actions for a merged or closed pull", () => {
    const merged = makePull({ pr_state: "merged", merged: true });
    const closed = makePull({ pr_state: "closed", merged: false });
    for (const pull of [merged, closed]) {
      const html = renderToStaticMarkup(
        <ThreadPullsBar
          {...baseProps({
            pulls: [pull],
            onPullAction: async () => {},
            actionHandlers: noopHandlers(),
          })}
        />,
      );
      expect(html).not.toContain('data-pr-action="approve"');
      expect(html).not.toContain('data-pr-action="merge"');
      // Watch/unlink and the status link still render.
      expect(html).toContain('data-pr-unlink="pr_1"');
    }
  });

  it("renders no actions when onPullAction is absent", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar {...baseProps({ pulls: [makePull()] })} />,
    );
    expect(html).toContain('data-pr-watch="pr_1"');
    expect(html).toContain('data-pr-unlink="pr_1"');
    expect(html).not.toContain('data-pr-action="approve"');
    expect(html).not.toContain("pr-chip-actions");
  });

  it("renders the compact error row with a dismiss button when an action failed", () => {
    const onDismissActionError = vi.fn();
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [makePull()],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
          prActionError: "PR merge failed: HTTP 409",
          onDismissActionError,
        })}
      />,
    );
    expect(html).toContain("data-pr-action-error");
    expect(html).toContain("PR merge failed: HTTP 409");
    expect(html).toContain("data-pr-action-error-dismiss");
    // Still inside the same bar — no second strip.
    expect(html).not.toContain("pr-action-strip");
  });

  it("hides Approve/Reject and shows a 'Your PR' chip when the viewer authored the PR", () => {
    // Gitea rejects self-approval with 422, so self-authored PRs must not
    // offer Approve/Request Changes at all.
    const pull = makePull({ author: "kit" });
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [pull],
          viewerLogin: "Kit", // case-insensitive match
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );
    expect(html).not.toContain('data-pr-action="approve"');
    expect(html).not.toContain('data-pr-action="request_changes"');
    expect(html).toContain('data-pr-action="merge"');
    expect(html).toContain('data-pr-action="close"');
    expect(html).toContain("Your PR");
    expect(html).toContain('data-pr-your-pr="pr_1"');
  });

  it("keeps Approve/Reject when the viewer is not the author", () => {
    const pull = makePull({ author: "kit" });
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [pull],
          viewerLogin: "someone-else",
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );
    expect(html).toContain('data-pr-action="approve"');
    expect(html).toContain('data-pr-action="request_changes"');
    expect(html).not.toContain("Your PR");
  });

  it("shows the merge-method selector and a checked delete-branch box when merge is armed", () => {
    const pull = makePull();
    const handlers = {
      ...noopHandlers(),
      getState: (): PrActionUiState => ({
        armed: "merge",
        busy: null,
        note: "",
      }),
    };
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [pull],
          onPullAction: async () => {},
          actionHandlers: handlers,
        })}
      />,
    );
    expect(html).toContain("data-pr-merge-opts");
    expect(html).toContain("data-pr-merge-method");
    expect(html).toContain("data-pr-delete-branch");
    expect(html).toContain("checked");
    expect(html).toContain("Delete branch");
  });
});

describe("ThreadPullsBar — settled PR auto-collapse", () => {
  const mergedPull = (id: string, num: number) =>
    makePull({ id, number: num, pr_state: "merged", merged: true });

  it("renders an open PR directly and collapses settled PRs behind the toggle", () => {
    const open = makePull();
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [open, mergedPull("pr_2", 7), mergedPull("pr_3", 8)],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );
    // Open PR renders as a chip.
    expect(html).toContain('data-thread-pr="pr_1"');
    // Settled PRs are hidden behind the quiet toggle.
    expect(html).toContain("data-pr-settled-toggle");
    expect(html).not.toContain('data-thread-pr="pr_2"');
    expect(html).not.toContain('data-thread-pr="pr_3"');
    expect(html).toContain("2 merged");
  });

  it("collapses 2+ settled PRs even with no open PRs", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [
            mergedPull("pr_2", 7),
            makePull({ id: "pr_3", number: 8, pr_state: "closed" }),
          ],
        })}
      />,
    );
    expect(html).toContain("data-pr-settled-toggle");
    expect(html).not.toContain('data-thread-pr="pr_2"');
    expect(html).not.toContain('data-thread-pr="pr_3"');
    expect(html).toContain("2 settled");
  });

  it("renders a single settled PR directly with no toggle (backwards compatible)", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar {...baseProps({ pulls: [mergedPull("pr_1", 42)] })} />,
    );
    expect(html).not.toContain("data-pr-settled-toggle");
    expect(html).toContain('data-thread-pr="pr_1"');
    expect(html).toContain("merged");
  });

  it("collapses a single settled PR when an open PR sits alongside it", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar {...baseProps({ pulls: [makePull(), mergedPull("pr_2", 7)] })} />,
    );
    expect(html).toContain("data-pr-settled-toggle");
    expect(html).toContain("data-pr-settled-clear");
    expect(html).not.toContain('data-thread-pr="pr_2"');
  });

  it("always renders data-pr-unlink (×) on a merged + settled PR and omits redundant settled badge", () => {
    const mergedSettled = makePull({
      id: "pr_ms",
      number: 214,
      pr_state: "merged",
      merged: true,
      watch_state: "settled",
    });
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [mergedSettled],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );
    expect(html).toContain('data-thread-pr="pr_ms"');
    expect(html).toContain("pr-chip-controls");
    expect(html).toContain('data-pr-unlink="pr_ms"');
    expect(html).toContain(">merged<");
    expect(html).not.toContain(">settled<");
    expect(html).not.toContain('data-pr-watch="pr_ms"');
    expect(html).not.toContain("pr-chip-divider");
    expect(html).not.toContain("data-pr-settled-clear");
  });

  it("always renders data-pr-unlink (×) on a closed + settled PR", () => {
    const closedSettled = makePull({
      id: "pr_cs",
      number: 215,
      pr_state: "closed",
      merged: false,
      watch_state: "settled",
    });
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [closedSettled],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );
    expect(html).toContain('data-thread-pr="pr_cs"');
    expect(html).toContain('data-pr-unlink="pr_cs"');
    expect(html).toContain(">closed<");
    expect(html).not.toContain(">settled<");
  });

  it("renders data-pr-settled-clear next to data-pr-settled-toggle when 2+ settled PRs collapse", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [
            makePull({
              id: "pr_m1",
              number: 101,
              pr_state: "merged",
              merged: true,
              watch_state: "settled",
            }),
            makePull({
              id: "pr_m2",
              number: 102,
              pr_state: "merged",
              merged: true,
              watch_state: "settled",
            }),
          ],
        })}
      />,
    );
    expect(html).toContain("data-pr-settled-toggle");
    expect(html).toContain("data-pr-settled-clear");
    expect(html).toContain("2 merged");
    expect(html).toContain(">Clear<");
  });
});

describe("ThreadPullsBar — clean two-zone chip markup", () => {
  it("splits identity (.pr-chip-main) from controls (.pr-chip-controls) with a divider", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [makePull()],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );
    expect(html).toContain("pr-chip-main");
    expect(html).toContain("pr-chip-controls");
    expect(html).toContain("pr-chip-divider");
    // Unified action styling classes (one 26px rhythm, no queue-btn mixing).
    expect(html).toContain("pr-action-approve");
    expect(html).toContain("pr-action-request_changes");
    expect(html).toContain("pr-action-merge");
    expect(html).toContain("pr-action-close");
    expect(html).toContain("pr-action-watch");
    expect(html).toContain("pr-action-unlink");
    expect(html).not.toContain("queue-btn");
  });

  it("keeps the armed confirmation controls clean (.pr-action-note styling hook)", () => {
    const handlers = {
      ...noopHandlers(),
      getState: (): PrActionUiState => ({
        armed: "request_changes",
        busy: null,
        note: "",
      }),
    };
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [makePull()],
          onPullAction: async () => {},
          actionHandlers: handlers,
        })}
      />,
    );
    expect(html).toContain("data-pr-action-note");
    expect(html).toContain("pr-action-armed");
  });
});

describe("ThreadPullsBar — 1-line open PR overflow clamp & drawer", () => {
  const openPull = (
    id: string,
    num: number,
    overrides: Partial<ThreadPullRequest> = {},
  ) => makePull({ id, number: num, title: `PR #${num}`, ...overrides });

  it("clamps 3 healthy open PRs to 1 row + collapsed toggle showing +2 more", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [
            openPull("pr_1", 101),
            openPull("pr_2", 102),
            openPull("pr_3", 103),
          ],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );

    // Lead PR renders directly; the remaining 2 stay behind the fold.
    expect(html).toContain('data-thread-pr="pr_1"');
    expect(html).not.toContain('data-thread-pr="pr_2"');
    expect(html).not.toContain('data-thread-pr="pr_3"');

    // Collapsed overflow toggle in the compact footer strip.
    expect(html).toContain("pr-bar-footer");
    expect(html).toContain('data-pr-active-toggle="collapsed"');
    expect(html).toContain('aria-expanded="false"');
    expect(html).toContain("+2 more open");
    expect(html).not.toContain("pr-chip-list-scroll");
    expect(html).not.toContain("data-pr-action-strip");
  });

  it("floats a failing CI open PR to the visible lead row so broken CI is never hidden", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [
            openPull("pr_1", 101, { ci_state: "success" }),
            openPull("pr_2", 102, { ci_state: "pending" }),
            openPull("pr_3", 103, { ci_state: "failure" }),
          ],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );

    // The failing 3rd PR floats to row 1; the 2 non-failing PRs stay hidden.
    expect(html).toContain('data-thread-pr="pr_3"');
    expect(html).not.toContain('data-thread-pr="pr_1"');
    expect(html).not.toContain('data-thread-pr="pr_2"');
    expect(html).toContain('data-pr-active-toggle="collapsed"');
    expect(html).toContain("+2 more open");
  });

  it("also floats a poll-error open PR to the visible lead row", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [
            openPull("pr_1", 101, { ci_state: "success" }),
            openPull("pr_2", 102, {
              ci_state: "success",
              last_poll_error: "502 bad gateway",
            }),
          ],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );

    expect(html).toContain('data-thread-pr="pr_2"');
    expect(html).not.toContain('data-thread-pr="pr_1"');
    expect(html).toContain('data-pr-active-toggle="collapsed"');
    expect(html).toContain("+1 more open");
  });

  it("omits data-pr-active-toggle when there is only 1 open PR", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [openPull("pr_1", 101)],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );

    expect(html).toContain('data-thread-pr="pr_1"');
    expect(html).not.toContain("data-pr-active-toggle");
    expect(html).not.toContain("pr-bar-footer");
  });

  it("coexists cleanly with settled toggle and Clear in one .pr-bar-footer strip", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [
            openPull("pr_1", 101),
            openPull("pr_2", 102),
            openPull("pr_3", 103),
            makePull({ id: "pr_m1", number: 91, pr_state: "merged", merged: true }),
            makePull({ id: "pr_m2", number: 92, pr_state: "merged", merged: true }),
          ],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
        })}
      />,
    );

    // Only the lead open PR renders directly.
    expect(html).toContain('data-thread-pr="pr_1"');
    expect(html).not.toContain('data-thread-pr="pr_2"');
    expect(html).not.toContain('data-thread-pr="pr_3"');
    expect(html).not.toContain('data-thread-pr="pr_m1"');
    expect(html).not.toContain('data-thread-pr="pr_m2"');

    // One single compact footer strip holds all three controls.
    expect(html.match(/class="pr-bar-footer"/g)).toHaveLength(1);
    expect(html).toContain('data-pr-active-toggle="collapsed"');
    expect(html).toContain("+2 more open");
    expect(html).toContain('data-pr-settled-toggle="collapsed"');
    expect(html).toContain("2 merged");
    expect(html).toContain("data-pr-settled-clear");
  });

  it("renders all open PRs in a bounded .pr-chip-list-scroll drawer when expanded", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [
            openPull("pr_1", 101),
            openPull("pr_2", 102),
            openPull("pr_3", 103),
          ],
          onPullAction: async () => {},
          actionHandlers: noopHandlers(),
          defaultActiveExpanded: true,
        })}
      />,
    );

    expect(html).toContain("pr-chip-list-scroll");
    expect(html).toContain('data-thread-pr="pr_1"');
    expect(html).toContain('data-thread-pr="pr_2"');
    expect(html).toContain('data-thread-pr="pr_3"');
    expect(html).toContain('data-pr-unlink="pr_1"');
    expect(html).toContain('data-pr-unlink="pr_2"');
    expect(html).toContain('data-pr-unlink="pr_3"');
    expect(html).toContain('data-pr-active-toggle="expanded"');
    expect(html).toContain('aria-expanded="true"');
    expect(html).toContain("Show fewer");
  });

  it("keeps a non-lead armed PR visible even while collapsed so confirmations are never lost", () => {
    const handlers = {
      ...noopHandlers(),
      getState: (prId: string): PrActionUiState =>
        prId === "pr_3"
          ? { armed: "merge", busy: null, note: "" }
          : IDLE_PR_ACTION_STATE,
    };
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps({
          pulls: [
            openPull("pr_1", 101),
            openPull("pr_2", 102),
            openPull("pr_3", 103),
          ],
          onPullAction: async () => {},
          actionHandlers: handlers,
        })}
      />,
    );

    // Lead PR + armed PR stay visible; pr_2 remains folded behind +1 more open.
    expect(html).toContain('data-thread-pr="pr_1"');
    expect(html).toContain('data-thread-pr="pr_3"');
    expect(html).toContain("Confirm merge?");
    expect(html).not.toContain('data-thread-pr="pr_2"');
    expect(html).toContain('data-pr-active-toggle="collapsed"');
    expect(html).toContain("+1 more open");
  });
});

describe("QuestionCard — legacy questions_json defense in depth", () => {
  const questionProps = {
    onRespond: async () => {},
    onCancel: async () => {},
    onError: () => {},
  };

  const baseQuestion = {
    id: "uq_1",
    thread_id: "t_1",
    status: "pending" as const,
    expires_at: "2026-12-05T12:00:00Z",
    created_at: "2026-12-05T11:00:00Z",
  };

  it("renders cleanly (no throw) when questions is undefined but questions_json carries the items", () => {
    const question = {
      ...baseQuestion,
      questions: undefined,
      questions_json: JSON.stringify([
        { id: "q1", question: "Proceed?", options: [{ label: "yes" }] },
      ]),
    };
    let html = "";
    expect(() => {
      html = renderToStaticMarkup(
        <QuestionCard question={question} {...questionProps} />,
      );
    }).not.toThrow();
    expect(html).toContain('data-question-card="uq_1"');
    expect(html).toContain('data-question-item="q1"');
    expect(html).toContain("Proceed?");
  });

  it("renders cleanly (no throw) when questions is empty/missing and questions_json is absent", () => {
    for (const q of [
      { ...baseQuestion, questions: undefined },
      { ...baseQuestion, questions: [] },
      { ...baseQuestion, questions: null },
      { ...baseQuestion, questions: undefined, questions_json: "not json{" },
    ]) {
      let html = "";
      expect(() => {
        html = renderToStaticMarkup(
          <QuestionCard question={q} {...questionProps} />,
        );
      }).not.toThrow();
      expect(html).toContain('data-question-card="uq_1"');
    }
  });
});
