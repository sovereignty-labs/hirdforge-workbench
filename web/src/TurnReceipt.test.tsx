import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import type { Diff, TurnReceipt as TurnReceiptData, TurnView } from "./api";
import {
  acceptPanelWorktreeHead,
  DiffScopeCache,
  formatDiffMissingNotice,
  reconcileWorktreeHead,
  resolveDiffNavigation,
  resolveUncommittedMissingReason,
} from "./gitPanelShared";
import { pairToolLines } from "./toolPairing";
import {
  formatReceiptModelLabel,
  receiptFileShortName,
  shouldShowTurnReceipt,
  TurnReceipt,
} from "./TurnReceipt";
import { TurnBlock } from "./TranscriptTurn";

const baseReceipt: TurnReceiptData = {
  files: [
    { path: "src/math.js", additions: 5, deletions: 1, status: "M" },
    { path: "src/math.test.js", additions: 5, deletions: 1, status: "A" },
  ],
  total_files: 2,
  total_additions: 10,
  total_deletions: 2,
  elapsed_ms: 10_000,
  model: "qwen4-35b",
  endpoint_label: "local",
  worktree_head: "abc1234+dirty:deadbeef1234",
  attribution: "turn_delta",
  checks: {
    status: "passed",
    summary: "3 tests passed",
    passed_count: 3,
    tool_call_id: "c4",
  },
};

describe("TurnReceipt", () => {
  it("hides when zero files changed and no checks ran", () => {
    expect(
      shouldShowTurnReceipt({
        ...baseReceipt,
        files: [],
        total_files: 0,
        total_additions: 0,
        total_deletions: 0,
        checks: { status: "none", summary: "No checks recorded" },
      }),
    ).toBe(false);
    expect(shouldShowTurnReceipt(null)).toBe(false);
  });

  it("formats model + endpoint label cleanly without duplication", () => {
    expect(formatReceiptModelLabel(baseReceipt)).toBe("local qwen4-35b");
    expect(
      formatReceiptModelLabel({
        ...baseReceipt,
        endpoint_label: "opencode",
        model: "opencode/kimi",
      }),
    ).toBe("opencode/kimi");
  });

  it("shortens deep file paths cleanly for chips", () => {
    expect(receiptFileShortName("math.js")).toBe("math.js");
    expect(receiptFileShortName("src/math.js")).toBe("src/math.js");
    expect(receiptFileShortName("pkg/internal/core/math.js")).toBe("core/math.js");
  });

  it("renders passed checks, diff summary, elapsed time, model, file chips, and prominent Review changes CTA", () => {
    const html = renderToStaticMarkup(
      <TurnReceipt
        receipt={baseReceipt}
        currentWorktreeHead={baseReceipt.worktree_head}
        onReviewChanges={() => {}}
      />,
    );
    expect(html).toContain("data-turn-receipt");
    expect(html).toContain('data-receipt-checks="passed"');
    expect(html).toContain("3 tests passed");
    expect(html).toContain("2 files");
    expect(html).toContain("+10");
    expect(html).toContain("−2");
    expect(html).toContain("10s");
    expect(html).toContain("local qwen4-35b");
    expect(html).toContain('data-receipt-file="src/math.js"');
    expect(html).toContain('data-receipt-file="src/math.test.js"');
    expect(html).toContain("btn btn-primary turn-receipt-review");
    expect(html).toContain("Review changes →");
    expect(html).not.toContain("Worktree updated since receipt");
  });

  it("renders clickable failed check button and honors strict-honesty summaries", () => {
    const failedReceipt: TurnReceiptData = {
      ...baseReceipt,
      checks: {
        status: "failed",
        summary: "Checks failed",
        tool_call_id: "c9",
      },
    };
    const html = renderToStaticMarkup(
      <TurnReceipt
        receipt={failedReceipt}
        onInspectToolCall={vi.fn()}
        onReviewChanges={vi.fn()}
      />,
    );
    expect(html).toContain('data-receipt-checks="failed"');
    expect(html).toContain("data-receipt-failed-btn");
    expect(html).toContain("Checks failed");

    const plainPassHtml = renderToStaticMarkup(
      <TurnReceipt
        receipt={{
          ...baseReceipt,
          checks: { status: "passed", summary: "Test command passed" },
        }}
      />,
    );
    expect(plainPassHtml).toContain("Test command passed");
  });

  it("marks stale worktree head and worktree_changes attribution", () => {
    const html = renderToStaticMarkup(
      <TurnReceipt
        receipt={{ ...baseReceipt, attribution: "worktree_changes" }}
        currentWorktreeHead="different-head-9999"
      />,
    );
    expect(html).toContain("data-receipt-stale");
    expect(html).toContain("Worktree updated since receipt");
    expect(html).toContain("data-receipt-worktree-changes");
    expect(html).toContain("worktree changes");
  });

  it("caps inline file chips at 6 with an overflow +N more chip", () => {
    const manyFiles = Array.from({ length: 10 }, (_, i) => ({
      path: `src/file${i}.ts`,
      additions: 2,
      deletions: 0,
      status: "M",
    }));
    const html = renderToStaticMarkup(
      <TurnReceipt
        receipt={{
          ...baseReceipt,
          files: manyFiles,
          total_files: 10,
          total_additions: 20,
          total_deletions: 0,
        }}
        onReviewChanges={() => {}}
      />,
    );
    expect((html.match(/data-receipt-file=/g) ?? []).length).toBe(6);
    expect(html).toContain("data-receipt-more");
    expect(html).toContain("+4 more");
  });
});

describe("TurnBlock — receipt integration & deduplicated tool/duration stats", () => {
  it("renders persisted TurnReceipt and does not duplicate tool count or turn wall time in turn-meta", () => {
    const turn: TurnView = {
      id: "u_1_abc",
      session_id: "s_1_abc",
      endpoint_id: "e_1",
      model: "qwen4-35b",
      effort: null,
      access_mode: "standard",
      state: "finished",
      started_at: "2026-12-13T18:00:00Z",
      finished_at: "2026-12-13T18:00:10Z",
      tool_lines: [
        {
          ts: "2026-12-13T18:00:01Z",
          kind: "tool_start",
          payload: {
            call_id: "c1",
            tool: "write",
            args_excerpt: '{"path":"src/math.js"}',
            started_at: "2026-12-13T18:00:01Z",
          },
        },
        {
          ts: "2026-12-13T18:00:02Z",
          kind: "tool_end",
          payload: {
            call_id: "c1",
            tool: "write",
            ok: true,
            result_excerpt: "ok",
            duration_ms: 713,
            evidence: { summary: "wrote src/math.js", path: "src/math.js" },
          },
        },
      ],
      receipt: baseReceipt,
    };

    const html = renderToStaticMarkup(
      <TurnBlock
        threadId="t_1"
        turn={turn}
        messages={[
          {
            id: "m_1",
            turn_id: turn.id,
            role: "user",
            text: "Add math helpers",
            attachments: [],
            created_at: "2026-12-13T18:00:00Z",
          },
          {
            id: "m_2",
            turn_id: turn.id,
            role: "assistant",
            text: "Added math helpers.",
            attachments: [],
            created_at: "2026-12-13T18:00:10Z",
          },
        ]}
        artifacts={[]}
        harnesses={null}
        currentWorktreeHead={baseReceipt.worktree_head}
        onReviewChanges={() => {}}
        onDeleteArtifact={() => {}}
      />,
    );

    // ToolFold owns tool count + tool duration (1 tool · 713ms).
    expect(html).toContain("1 tool · 713ms");
    // TurnReceipt owns total elapsed time (10s) and file chips.
    expect(html).toContain("data-turn-receipt");
    expect(html).toContain("Review changes →");
    // .turn-meta must NOT duplicate tool count or wallMs.
    const metaStart = html.indexOf("turn-meta");
    expect(metaStart).toBeGreaterThan(-1);
    const metaSlice = html.slice(metaStart);
    expect(metaSlice).not.toContain("713ms");
    expect(metaSlice).not.toContain("1 tool");
    expect(metaSlice).not.toContain('title="turn wall time"');
  });
});

describe("B5/B6/B7 — freshness reconciliation, deep-link diff nav, and failed tool diagnostics", () => {
  it("B5: reconcileWorktreeHead ignores stale panel head after a subsequent turn advances the epoch", () => {
    // Same epoch: fresh panel commit overrides older msgs.worktree_head.
    expect(
      reconcileWorktreeHead({
        msgsHead: "rev1",
        panelHead: { head: "rev2", epoch: "t_1:1:rev1:s_1:0" },
        currentEpoch: "t_1:1:rev1:s_1:0",
      }),
    ).toBe("rev2");

    // Subsequent turn completes: epoch advances -> stale panelHead ("rev2") MUST NOT override msgsHead ("rev3")!
    expect(
      reconcileWorktreeHead({
        msgsHead: "rev3",
        panelHead: { head: "rev2", epoch: "t_1:1:rev1:s_1:0" },
        currentEpoch: "t_1:2:rev3:s_2:0",
      }),
    ).toBe("rev3");
  });

  it("B5: DiffScopeCache invalidates sibling scopes on new worktree_head and acceptPanelWorktreeHead rejects older fetch orders", () => {
    const cache = new DiffScopeCache(10);
    const makeDiff = (threadId: string, head: string): Diff => ({
      thread_id: threadId,
      branch: "wb/test",
      base_branch: "main",
      staged: "",
      unstaged: "",
      untracked: "",
      ahead_commits: 0,
      worktree_head: head,
      files: [],
    });
    const diffV1 = makeDiff("t_1", "rev1");
    const diffV2 = makeDiff("t_1", "rev2");
    const diffOtherThread = makeDiff("t_2", "other1");

    const e1 = cache.put("t_1:all:n1", "t_1", diffV1);
    const eOther = cache.put("t_2:all:n1", "t_2", diffOtherThread);
    expect(e1.fetchOrder).toBe(1);
    expect(eOther.fetchOrder).toBe(2);

    // Fresh network fetch on sibling scope returns newer head rev2 ->
    // invalidates stale t_1:all:n1 entry without touching t_2.
    const e2 = cache.put("t_1:uncommitted:n1", "t_1", diffV2);
    expect(e2.fetchOrder).toBe(3);
    expect(cache.get("t_1:all:n1")).toBeUndefined();
    expect(cache.get("t_1:uncommitted:n1")?.diff.worktree_head).toBe("rev2");
    expect(cache.get("t_2:all:n1")?.diff.worktree_head).toBe("other1");

    // Monotonic order guard: an older cached scope (order 1) must NEVER
    // overwrite a newer published revision (order 3) in the same epoch.
    const epoch = "t_1:1:rev1:s_1:0";
    let current = acceptPanelWorktreeHead(null, {
      head: "rev2",
      epoch,
      order: e2.fetchOrder,
    });
    expect(current).toEqual({ head: "rev2", epoch, order: 3 });

    current = acceptPanelWorktreeHead(current, {
      head: "rev1",
      epoch,
      order: e1.fetchOrder,
    });
    expect(current).toEqual({ head: "rev2", epoch, order: 3 });
  });

  it("B6: resolveDiffNavigation switches uncommitted->all, distinguishes truncated/base_unavailable/removed, focuses hits, and clears on Review changes", () => {
    const files = [{ path: "src/math.js" }];
    // Missing from uncommitted -> switch scope to "all"
    expect(
      resolveDiffNavigation({
        navRequest: { file: "src/committed.js", nonce: 1 },
        files,
        scope: "uncommitted",
        loading: false,
        hasDiff: true,
        alreadyEscalatedNonce: 0,
      }),
    ).toEqual({ kind: "switch_scope_all", file: "src/committed.js" });

    // Still missing in complete base-compared "all" -> honest "removed" notice
    expect(
      resolveDiffNavigation({
        navRequest: { file: "src/committed.js", nonce: 1 },
        files,
        scope: "all",
        loading: false,
        hasDiff: true,
        alreadyEscalatedNonce: 1,
      }),
    ).toEqual({ kind: "missing", file: "src/committed.js", reason: "removed" });
    expect(formatDiffMissingNotice("removed")).toBe(
      "is no longer in this worktree diff.",
    );

    // Missing when diff is truncated -> honest display-cap notice (never claim removed!)
    expect(
      resolveDiffNavigation({
        navRequest: { file: "src/huge.js", nonce: 4 },
        files,
        scope: "all",
        loading: false,
        hasDiff: true,
        alreadyEscalatedNonce: 4,
        truncated: true,
        baseUnavailable: true,
      }),
    ).toEqual({ kind: "missing", file: "src/huge.js", reason: "truncated" });
    expect(formatDiffMissingNotice("truncated")).toBe(
      "may be omitted because this diff exceeded the display cap.",
    );

    // Missing when base_unavailable -> honest base-comparison notice (never claim removed!)
    expect(
      resolveDiffNavigation({
        navRequest: { file: "src/committed-only.js", nonce: 5 },
        files,
        scope: "all",
        loading: false,
        hasDiff: true,
        alreadyEscalatedNonce: 5,
        truncated: false,
        baseUnavailable: true,
      }),
    ).toEqual({
      kind: "missing",
      file: "src/committed-only.js",
      reason: "base_unavailable",
    });
    expect(formatDiffMissingNotice("base_unavailable")).toBe(
      "may be in committed changes; base branch comparison is unavailable.",
    );

    // Present -> focus exact index
    expect(
      resolveDiffNavigation({
        navRequest: { file: "src/math.js", nonce: 2 },
        files,
        scope: "all",
        loading: false,
        hasDiff: true,
        alreadyEscalatedNonce: 0,
      }),
    ).toEqual({ kind: "focus", file: "src/math.js", index: 0 });

    // "Review changes →" passes file: undefined -> clears prior focus highlight
    expect(
      resolveDiffNavigation({
        navRequest: { file: undefined, nonce: 3 },
        files,
        scope: "all",
        loadedScope: "all",
        loading: false,
        hasDiff: true,
        alreadyEscalatedNonce: 0,
      }),
    ).toEqual({ kind: "clear" });
  });

  it("B6: waits for loadedScope === scope after uncommitted->all switch and suppresses missing notice on fetch error", () => {
    const uncommittedFiles = [{ path: "src/dirty.js" }];
    const allFiles = [{ path: "src/dirty.js" }, { path: "src/committed.js" }];

    // Step 1: On uncommitted scope, committed.js triggers escalation to "all".
    expect(
      resolveDiffNavigation({
        navRequest: { file: "src/committed.js", nonce: 10 },
        files: uncommittedFiles,
        scope: "uncommitted",
        loadedScope: "uncommitted",
        loading: false,
        hasDiff: true,
        hasError: false,
        alreadyEscalatedNonce: 0,
      }),
    ).toEqual({ kind: "switch_scope_all", file: "src/committed.js" });

    // Step 2: Immediately after setScope("all"), before the new fetch sets loading=true,
    // loadedScope is still "uncommitted" -> MUST return "idle", NOT premature "missing"!
    expect(
      resolveDiffNavigation({
        navRequest: { file: "src/committed.js", nonce: 10 },
        files: uncommittedFiles,
        scope: "all",
        loadedScope: "uncommitted",
        loading: false,
        hasDiff: true,
        hasError: false,
        alreadyEscalatedNonce: 10,
      }),
    ).toEqual({ kind: "idle" });

    // Step 3a: If the "all" fetch fails (hasError=true), MUST stay "idle" (no false missing notice!).
    expect(
      resolveDiffNavigation({
        navRequest: { file: "src/committed.js", nonce: 10 },
        files: [],
        scope: "all",
        loadedScope: null,
        loading: false,
        hasDiff: false,
        hasError: true,
        alreadyEscalatedNonce: 10,
      }),
    ).toEqual({ kind: "idle" });

    // Step 3b: Once the "all" diff loads (loadedScope="all"), focuses committed.js at index 1.
    expect(
      resolveDiffNavigation({
        navRequest: { file: "src/committed.js", nonce: 10 },
        files: allFiles,
        scope: "all",
        loadedScope: "all",
        loading: false,
        hasDiff: true,
        hasError: false,
        alreadyEscalatedNonce: 10,
      }),
    ).toEqual({ kind: "focus", file: "src/committed.js", index: 1 });
  });

  it("B7: pairToolLines preserves trailing result_excerpt diagnostics for reloaded failed checks", () => {
    const trailingFailure =
      "compiling...\n…\nFAIL src/math.test.ts\nAssertionError: expected 5 to equal 4";
    const paired = pairToolLines({
      tool_lines: [
        {
          kind: "tool_start",
          payload: {
            call_id: "c9",
            tool: "exec",
            args_excerpt: '{"command":"npx vitest run"}',
          },
        },
        {
          kind: "tool_end",
          payload: {
            call_id: "c9",
            tool: "exec",
            ok: false,
            result_excerpt: trailingFailure,
            duration_ms: 420,
            evidence: {
              summary: trailingFailure,
              command: "npx vitest run",
            },
          },
        },
      ],
    });
    expect(paired).toHaveLength(1);
    expect(paired[0]?.end?.result_excerpt).toContain(
      "AssertionError: expected 5 to equal 4",
    );
  });

  it("B3: TurnReceipt renders partial snapshot honestly without fabricated line totals", () => {
    const html = renderToStaticMarkup(
      <TurnReceipt
        receipt={{
          ...baseReceipt,
          total_additions: 0,
          total_deletions: 0,
          attribution: "worktree_changes",
          incomplete: true,
        }}
      />,
    );
    expect(html).toContain("(partial)");
    expect(html).not.toContain("+0");
  });

  it("P2 #04: resolveUncommittedMissingReason only returns 'committed' when targetFile is verified in matching-head All changes", () => {
    const allFiles = [{ path: "math.js" }];
    // 1. Target file present in All changes with matching worktree_head -> "committed"
    expect(
      resolveUncommittedMissingReason({
        targetFile: "math.js",
        baseReason: "removed",
        currentWorktreeHead: "head-1",
        allDiff: { worktree_head: "head-1" },
        allFiles,
      }),
    ).toBe("committed");
    expect(formatDiffMissingNotice("committed")).toBe(
      "has no uncommitted changes (committed on this worktree).",
    );

    // 2. Target file reverted (absent from All changes even though math.js is present) -> "removed"
    expect(
      resolveUncommittedMissingReason({
        targetFile: "math.test.js",
        baseReason: "removed",
        currentWorktreeHead: "head-1",
        allDiff: { worktree_head: "head-1" },
        allFiles,
      }),
    ).toBe("removed");

    // 3. All changes not yet loaded -> neutral "uncommitted"
    expect(
      resolveUncommittedMissingReason({
        targetFile: "math.test.js",
        baseReason: "removed",
        currentWorktreeHead: "head-1",
        allDiff: null,
        allFiles: undefined,
      }),
    ).toBe("uncommitted");
    expect(formatDiffMissingNotice("uncommitted")).toBe(
      "has no uncommitted changes.",
    );

    // 4. Stale/mismatched worktree_head on cached All changes -> neutral "uncommitted"
    expect(
      resolveUncommittedMissingReason({
        targetFile: "math.js",
        baseReason: "removed",
        currentWorktreeHead: "head-2",
        allDiff: { worktree_head: "head-1" },
        allFiles,
      }),
    ).toBe("uncommitted");

    // 4b. Both worktree_head values undefined or "" must NEVER match -> neutral "uncommitted"
    expect(
      resolveUncommittedMissingReason({
        targetFile: "math.js",
        baseReason: "removed",
        currentWorktreeHead: undefined,
        allDiff: { worktree_head: undefined },
        allFiles,
      }),
    ).toBe("uncommitted");
    expect(
      resolveUncommittedMissingReason({
        targetFile: "math.js",
        baseReason: "removed",
        currentWorktreeHead: "",
        allDiff: { worktree_head: "" },
        allFiles,
      }),
    ).toBe("uncommitted");

    // 5. Truncated or base_unavailable All changes where targetFile is absent -> honest fallback
    expect(
      resolveUncommittedMissingReason({
        targetFile: "math.test.js",
        baseReason: "removed",
        currentWorktreeHead: "head-1",
        allDiff: { worktree_head: "head-1", truncated: true },
        allFiles,
      }),
    ).toBe("truncated");
    expect(
      resolveUncommittedMissingReason({
        targetFile: "math.test.js",
        baseReason: "removed",
        currentWorktreeHead: "head-1",
        allDiff: { worktree_head: "head-1", base_unavailable: true },
        allFiles,
      }),
    ).toBe("base_unavailable");
  });
});
