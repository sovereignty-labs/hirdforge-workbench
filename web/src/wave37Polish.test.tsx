import type { ReactElement, ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { DecisionRecord, Diff, Thread, TurnReceipt as TurnReceiptData, TurnView } from "./api";
import { ThreadIntro } from "./App";
import { formatSessionModeSummary, SESSION_MODES } from "./appShared";
import { DiffViewer } from "./DiffViewer";
import {
  computeWorktreePathPopoverPosition,
  GitPanel,
  WorktreePathPopover,
} from "./GitPanel";
import {
  INITIAL_DRAWER_EXPAND_STATE,
  SPLIT_COMFORT_WIDTH_THRESHOLD,
  toggleManualDrawerExpand,
  transitionDrawerForViewMode,
} from "./gitPanelShared";
import {
  HELD_DIFF_MAX_LINES_PER_SIDE,
  HeldCardView,
  isRedundantEditReason,
  normalizeEditPayload,
  sliceDiffLines,
  StepDetail,
} from "./HeldCards";
import type { ToolLine } from "./liveState";
import { classifyToolFailures, ToolFold } from "./ToolLines";
import { TurnBlock } from "./TranscriptTurn";
import { TurnReceipt } from "./TurnReceipt";
import { parseStructuredDiffFiles } from "./unifiedDiff";
import { VoiceStatusContext } from "./VoiceContext";
import { shouldHideOfflineVoice, VoiceControls } from "./VoiceControls";
import themeCss from "./theme.css?raw";
import stylesCss from "./styles.css?raw";

function makeHeldRecord(overrides: Partial<DecisionRecord> = {}): DecisionRecord {
  return {
    id: "d_wave37",
    thread_id: "t_1",
    session_id: "s_1",
    mode: "standard",
    created_at: "2026-12-13T20:00:00Z",
    tool: "edit",
    args: { path: "math.js", old_str: "return a + b;", new_str: "return a * b;" },
    tier: "held",
    rule: "edit.inside",
    reason: "file edit: math.js",
    status: "pending",
    decided_at: null,
    verdict: null,
    decided_reason: null,
    modified_args: null,
    outcome: null,
    ...overrides,
  };
}

function makeThread(overrides: Partial<Thread> = {}): Thread {
  return {
    id: "t_polish_1",
    project_id: "p_1",
    title: "Polish check",
    branch: "wb/p_1_766ceee6/t_polish_1",
    base_branch: "main",
    worktree_path: "/tmp/demo-worktree/p_1/t_polish_1",
    access_mode: "standard",
    session: null,
    created_at: "2026-12-13T20:00:00Z",
    workspace_ownership: "owned",
    ...overrides,
  };
}

function makeScopedDiff(): Diff {
  return {
    thread_id: "t_polish_1",
    branch: "wb/p_1_766ceee6/t_polish_1",
    base_branch: "main",
    base_ref: "main",
    staged: "",
    unstaged: "",
    untracked: "",
    ahead_commits: 1,
    ahead: 1,
    behind: 0,
    scope: "all",
    all_count: 1,
    uncommitted_count: 1,
    files: [
      {
        path: "src/math.js",
        status: "M",
        additions: 1,
        deletions: 1,
        binary: false,
        truncated: false,
        diff: [
          "diff --git a/src/math.js b/src/math.js",
          "--- a/src/math.js",
          "+++ b/src/math.js",
          "@@ -1,3 +1,3 @@",
          " export function add(a, b) {",
          "-  return a - b;",
          "+  return a + b;",
          " }",
        ].join("\n"),
      },
    ],
  };
}

const sampleReceipt: TurnReceiptData = {
  files: [{ path: "src/math.js", additions: 2, deletions: 1, status: "M" }],
  total_files: 1,
  total_additions: 2,
  total_deletions: 1,
  elapsed_ms: 14_200,
  model: "qwen3.5-35b-a3b-iq4_xs",
  endpoint_label: "local",
  worktree_head: "head_1",
  attribution: "turn_delta",
  checks: {
    status: "passed",
    summary: "3 tests passed",
    passed_count: 3,
    tool_call_id: "c3",
  },
};

describe("Fix 1 — Human-readable approval diffs for single & batch edit payloads", () => {
  it("normalizes top-level old_str/new_str edits cleanly", () => {
    const res = normalizeEditPayload(
      { path: "math.js", old_str: "a + b", new_str: "a * b" },
      "edit",
    );
    expect(res).toEqual({
      path: "math.js",
      hunks: [{ oldStr: "a + b", newStr: "a * b" }],
    });
  });

  it("normalizes native batch edits arrays and renders separated red/green hunks", () => {
    const args = {
      path: "math.js",
      edits: [
        { old_str: "const x = 1;", new_str: "const x = 2;" },
        { old_str: "return x;", new_str: "return x * 2;", replace_all: true },
      ],
    };
    const normalized = normalizeEditPayload(args, "edit");
    expect(normalized).not.toBeNull();
    expect(normalized!.hunks).toHaveLength(2);
    expect(normalized!.hunks[1]?.replaceAll).toBe(true);

    const html = renderToStaticMarkup(
      <HeldCardView
        rec={makeHeldRecord({ args })}
        onDecide={async () => true}
        onError={() => {}}
      />,
    );
    expect(html).toContain("data-held-diff");
    expect(html).toContain("2 edits");
    expect(html).toContain("Edit 1 of 2");
    expect(html).toContain("Edit 2 of 2");
    expect(html).toContain("data-held-replace-all");
    expect(html).toContain("replace all occurrences");
    expect(html).toContain('class="diff-del">- const x = 1;');
    expect(html).toContain('class="diff-add">+ const x = 2;');
    expect(html).toContain('class="diff-add">+ return x * 2;');
    // Raw args tucked behind collapsed <details>, never open by default.
    expect(html).toContain("data-held-raw-args");
    expect(html).toContain("Show raw args");
    expect(html).not.toContain("<details class=\"held-raw-args\" open");
  });

  it("normalizes JSON-stringified batch edits arrays without showing escaped JSON on the card face", () => {
    const editsJson = JSON.stringify([
      { old_str: "foo()", new_str: "bar()" },
      { old_str: "baz()", new_str: "qux()" },
    ]);
    const args = { path: "math.js", edits: editsJson };
    const normalized = normalizeEditPayload(args, "edit");
    expect(normalized).toEqual({
      path: "math.js",
      hunks: [
        { oldStr: "foo()", newStr: "bar()" },
        { oldStr: "baz()", newStr: "qux()" },
      ],
    });

    const html = renderToStaticMarkup(
      <StepDetail tool="edit" args={args} fallback={JSON.stringify(args, null, 2)} headerTarget="math.js" />,
    );
    const diffEnd = html.indexOf("<details");
    expect(diffEnd).toBeGreaterThan(-1);
    const defaultFace = html.slice(0, diffEnd);
    expect(defaultFace).toContain("- foo()");
    expect(defaultFace).toContain("+ bar()");
    expect(defaultFace).toContain("- baz()");
    expect(defaultFace).toContain("+ qux()");
    expect(defaultFace).not.toContain('\\"old_str\\"');
  });

  it("falls back safely to raw payload without crashing on malformed JSON or invalid batch entries", () => {
    expect(normalizeEditPayload({ path: "math.js", edits: '[{"old_str": ' }, "edit")).toBeNull();
    expect(normalizeEditPayload({ path: "math.js", edits: "[]" }, "edit")).toBeNull();
    expect(normalizeEditPayload({ path: "math.js", edits: [{ old_str: "a" }] }, "edit")).toBeNull();
    expect(normalizeEditPayload({ path: "math.js", edits: [42] }, "edit")).toBeNull();
    expect(normalizeEditPayload({ command: "echo hi", edits: [{ old_str: "a", new_str: "b" }] }, "exec")).toBeNull();

    const malformed = { path: "math.js", edits: '[{"old_str": broken' };
    const fallback = JSON.stringify(malformed, null, 2);
    const html = renderToStaticMarkup(
      <StepDetail tool="edit" args={malformed} fallback={fallback} />,
    );
    expect(html).not.toContain("data-held-diff");
    expect(html).toContain("data-held-step");
    expect(html).toContain("broken");
  });

  it("caps huge edit hunks safely with a +N more lines indicator", () => {
    const huge = Array.from({ length: HELD_DIFF_MAX_LINES_PER_SIDE + 15 }, (_, i) => `line ${i + 1}`).join("\n");
    const sliced = sliceDiffLines(huge);
    expect(sliced.lines).toHaveLength(HELD_DIFF_MAX_LINES_PER_SIDE);
    expect(sliced.omitted).toBe(15);

    const html = renderToStaticMarkup(
      <StepDetail
        tool="edit"
        args={{ path: "big.ts", old_str: "old", new_str: huge }}
        fallback="{}"
        headerTarget="big.ts"
      />,
    );
    expect(html).toContain("data-held-diff-more");
    expect(html).toContain("+15 more lines");
  });

  it("visibly renders replace_all warning on single-entry edits arrays and top-level replace_all edits", () => {
    const singleBatchHtml = renderToStaticMarkup(
      <StepDetail
        tool="edit"
        args={{
          path: "math.js",
          edits: [{ old_str: "foo", new_str: "bar", replace_all: true }],
        }}
        fallback="{}"
        headerTarget="math.js"
      />,
    );
    expect(singleBatchHtml).toContain("data-held-replace-all");
    expect(singleBatchHtml).toContain("replace all occurrences");

    const topLevelHtml = renderToStaticMarkup(
      <StepDetail
        tool="edit"
        args={{
          path: "math.js",
          old_str: "foo",
          new_str: "bar",
          replace_all: true,
        }}
        fallback="{}"
        headerTarget="math.js"
      />,
    );
    expect(topLevelHtml).toContain("data-held-replace-all");
    expect(topLevelHtml).toContain("replace all occurrences");
  });

  it("hides raw policy rule ID from card header, removes duplicate path clutter, and states worktree scope near lease choice", () => {
    expect(isRedundantEditReason("edit", "math.js", "file edit: math.js")).toBe(true);
    expect(isRedundantEditReason("write", "math.js", "file edit: math.js")).toBe(false);
    expect(isRedundantEditReason("edit", "math.js", "outside workspace boundary")).toBe(false);

    const rec = makeHeldRecord({
      rule: "edit.inside",
      reason: "file edit: math.js",
      lease_options: [
        {
          scope: "worktree_edits_turn",
          label: "Allow edits this turn (15m max)",
          ttl_seconds: 900,
        },
      ],
    });
    const html = renderToStaticMarkup(
      <HeldCardView rec={rec} onDecide={async () => true} onError={() => {}} />,
    );

    // Header must NOT show raw internal policy rule chip like `edit.inside`.
    const headEnd = html.indexOf("</div>");
    const headSlice = html.slice(0, headEnd);
    expect(headSlice).not.toContain("edit.inside");

    // Redundant "file edit: math.js" subtitle and duplicate .held-step-path are omitted for edit.
    expect(html).not.toContain("data-held-reason");
    expect(html).not.toContain('class="held-step-path mono">math.js<');

    // Worktree scope is explicitly stated right under the trust lease actions.
    expect(html).toContain("data-held-lease-scope");
    expect(html).toContain("Isolated worktree only · auto-expires when turn ends");
  });
});

describe("Fix 2 — Width-aware Split drawer expansion, Wrap toggle, and compact drawer ergonomics", () => {
  it("auto-expands on Split when drawer width is below threshold and restores on Unified", () => {
    const start = INITIAL_DRAWER_EXPAND_STATE;
    expect(start).toEqual({ expanded: false, autoExpandedBySplit: false });

    // Switching to Split at 540px (< 820px) on 1280x800 auto-expands.
    const splitState = transitionDrawerForViewMode(start, "split", 540, 1280);
    expect(splitState).toEqual({ expanded: true, autoExpandedBySplit: true });

    // Switching back to Unified restores non-expanded drawer cleanly.
    const unifiedState = transitionDrawerForViewMode(splitState, "unified", 540, 1280);
    expect(unifiedState).toEqual({ expanded: false, autoExpandedBySplit: false });
  });

  it("preserves explicit manual expand toggle across Split <-> Unified switches", () => {
    const manualExpanded = toggleManualDrawerExpand(INITIAL_DRAWER_EXPAND_STATE);
    expect(manualExpanded).toEqual({ expanded: true, autoExpandedBySplit: false });

    // Entering Split keeps manual ownership.
    const onSplit = transitionDrawerForViewMode(manualExpanded, "split", 540, 1280);
    expect(onSplit).toEqual({ expanded: true, autoExpandedBySplit: false });

    // Returning to Unified does NOT collapse an explicitly manually expanded drawer.
    const onUnified = transitionDrawerForViewMode(onSplit, "unified", 540, 1280);
    expect(onUnified).toEqual({ expanded: true, autoExpandedBySplit: false });

    // Manual collapse while auto-expanded clears autoExpandedBySplit ownership.
    const autoSplit = transitionDrawerForViewMode(INITIAL_DRAWER_EXPAND_STATE, "split", 540, 1280);
    const manualCollapsed = toggleManualDrawerExpand(autoSplit);
    expect(manualCollapsed).toEqual({ expanded: false, autoExpandedBySplit: false });
  });

  it("stays side-by-side on Split when both drawer width and viewport are already wide", () => {
    const wide = transitionDrawerForViewMode(
      INITIAL_DRAWER_EXPAND_STATE,
      "split",
      SPLIT_COMFORT_WIDTH_THRESHOLD + 60,
      1920,
    );
    expect(wide).toEqual({ expanded: false, autoExpandedBySplit: false });
  });

  it("renders Wrap toggle, applies dv-wrap mode, strengthens Split divider, and tucks worktree path out of footer", () => {
    const html = renderToStaticMarkup(
      <GitPanel
        thread={makeThread()}
        liveNonce="live:0"
        initialDiff={makeScopedDiff()}
        initialViewMode="split"
        initialWrapLines
        onError={() => {}}
      />,
    );
    expect(html).toContain("data-diff-wrap-toggle");
    expect(html).toContain('aria-pressed="true"');
    expect(html).toContain("Wrap: On");
    expect(html).toContain('data-diff-wrap="true"');
    expect(html).toContain("dv-root dv-wrap");

    // Permanent footer row is gone; trigger lives in header and path stays accessible without footer clutter.
    expect(html).not.toContain("wt-footer-path");
    expect(html).toContain("data-git-worktree-info-toggle");
    expect(html).toContain("/tmp/demo-worktree/p_1/t_polish_1");

    // Verify footer itself contains only actions, not the raw path.
    const footerStart = html.indexOf("data-wt-footer");
    expect(footerStart).toBeGreaterThan(-1);
    expect(html.slice(footerStart)).not.toContain("/tmp/demo-worktree");

    // Verify stronger 2px center divider and wrap rules in CSS.
    expect(themeCss).toMatch(/\.dv-split-cell:first-child\s*\{[^}]*border-right:\s*2px solid var\(--line\);/);
    expect(stylesCss).toContain(".dv-root.dv-wrap .dv-code");

    // Direct DiffViewer default wrapLines=false check.
    const files = parseStructuredDiffFiles(makeScopedDiff().files!);
    const unwrappedHtml = renderToStaticMarkup(
      <DiffViewer threadId="t_1" files={files} viewMode="split" scope="all" />,
    );
    expect(unwrappedHtml).toContain('data-diff-wrap="false"');
  });

  it("portals the worktree path popover to document.body with viewport-clamped fixed coordinates so 380px drawers never clip", () => {
    // 380px drawer docked at the right edge of a 380px narrow viewport (worst-case narrow drawer).
    const narrowPos = computeWorktreePathPopoverPosition(
      { top: 10, bottom: 36, left: 268, right: 294 },
      { width: 380, height: 640 },
      { width: 340, height: 96 },
    );
    expect(narrowPos.left).toBe(8);
    expect(narrowPos.top).toBe(42);
    expect(narrowPos.maxWidth).toBe(340);
    expect(narrowPos.left + narrowPos.maxWidth).toBeLessThanOrEqual(380 - 8);

    // Ultra-narrow 320px viewport clamps maxWidth to viewport minus 16px margin.
    const tinyPos = computeWorktreePathPopoverPosition(
      { top: 600, bottom: 626, left: 280, right: 306 },
      { width: 320, height: 640 },
      { width: 340, height: 96 },
    );
    expect(tinyPos.maxWidth).toBe(304);
    expect(tinyPos.left).toBe(8);
    expect(tinyPos.top).toBe(600 - 96 - 6);
    expect(tinyPos.left + tinyPos.maxWidth).toBeLessThanOrEqual(320 - 8);

    const fakeBody = { nodeType: 1, tagName: "BODY" } as unknown as Element;
    const portalTree = WorktreePathPopover({
      worktreePath: "/tmp/demo-worktree/p_1/t_polish_1",
      copied: false,
      onCopy: () => {},
      position: narrowPos,
      portalContainer: fakeBody,
    });

    function findPortal(node: ReactNode): { containerInfo: unknown; children: ReactNode } | null {
      if (node && typeof node === "object" && "$$typeof" in node) {
        const anyNode = node as unknown as {
          $$typeof: symbol;
          containerInfo?: unknown;
          children?: ReactNode;
        };
        if (anyNode.$$typeof === Symbol.for("react.portal")) {
          return { containerInfo: anyNode.containerInfo, children: anyNode.children };
        }
      }
      return null;
    }

    const portal = findPortal(portalTree);
    expect(portal).not.toBeNull();
    expect(portal!.containerInfo).toBe(fakeBody);
    const popHtml = renderToStaticMarkup(portal!.children as ReactElement);
    expect(popHtml).toContain("data-git-worktree-popover");
    expect(popHtml).toContain("data-copy-worktree-path");
    expect(popHtml).toContain("/tmp/demo-worktree/p_1/t_polish_1");
    expect(popHtml).toContain("position:fixed");
    expect(popHtml).toContain("max-width:340px");
    expect(popHtml).toContain("left:8px");
  });

  it("softens TurnReceipt Review changes CTA to calm Viewing changes when Review Drawer is open", () => {
    const closedHtml = renderToStaticMarkup(
      <TurnReceipt
        receipt={sampleReceipt}
        reviewDrawerOpen={false}
        onReviewChanges={() => {}}
      />,
    );
    expect(closedHtml).toContain("btn btn-primary turn-receipt-review");
    expect(closedHtml).toContain("Review changes →");
    expect(closedHtml).not.toContain("data-receipt-viewing");

    const openHtml = renderToStaticMarkup(
      <TurnReceipt
        receipt={sampleReceipt}
        reviewDrawerOpen={true}
        onReviewChanges={() => {}}
      />,
    );
    expect(openHtml).toContain("btn btn-quiet turn-receipt-review is-viewing");
    expect(openHtml).toContain('data-receipt-viewing="true"');
    expect(openHtml).toContain("Viewing changes");
    expect(openHtml).not.toContain("Review changes →");
  });
});

describe("Fix 3 — De-duplicate status & metadata noise", () => {
  const mkTool = (
    id: string,
    tool: string,
    ok: boolean,
    denied?: string,
    targetPath = "src/math.js",
  ): ToolLine => ({
    call_id: id,
    tool,
    args_excerpt: JSON.stringify({ path: targetPath }),
    ...(denied ? { denied } : {}),
    end: {
      ok,
      duration_ms: 250,
      evidence: { summary: ok ? "ok" : "error", path: targetPath },
    },
  });

  it("requires concrete same-tool/same-target retry evidence and never masks unrelated or final failures as retried", () => {
    const retriedTools = [
      mkTool("c1", "edit", false, undefined, "src/math.js"),
      mkTool("c2", "edit", false, undefined, "src/math.js"),
      mkTool("c3", "edit", true, undefined, "src/math.js"),
      mkTool("c4", "exec", true, undefined, "npm test"),
    ];

    // Completed turn where both failed edits on src/math.js were followed by a successful edit on src/math.js -> "2 retried" (no red failed).
    const recovered = classifyToolFailures(retriedTools, {
      turnState: "finished",
      checksStatus: "passed",
    });
    expect(recovered.kind).toBe("recovered");
    expect(recovered.failedCount).toBe(0);
    expect(recovered.recoveredCount).toBe(2);
    expect(recovered.label).toBe("2 retried");

    const recoveredHtml = renderToStaticMarkup(
      <ToolFold
        tools={retriedTools}
        defaultCollapsed
        turnState="finished"
        checksStatus="passed"
      />,
    );
    expect(recoveredHtml).toContain("data-tools-recovered");
    expect(recoveredHtml).toContain("2 retried");
    expect(recoveredHtml).toContain("in tools");
    expect(recoveredHtml).not.toContain("data-tools-failed");
    expect(recoveredHtml).not.toContain("2 failed");

    // Failed edit on math.js followed ONLY by successful read on math.js -> MUST stay red "1 failed"!
    const unrelatedFollowup = [
      mkTool("c1", "edit", false, undefined, "math.js"),
      mkTool("c2", "read", true, undefined, "math.js"),
    ];
    const unrelatedRes = classifyToolFailures(unrelatedFollowup, {
      turnState: "finished",
      checksStatus: "passed",
    });
    expect(unrelatedRes.kind).toBe("failed");
    expect(unrelatedRes.failedCount).toBe(1);
    expect(unrelatedRes.recoveredCount).toBe(0);
    expect(unrelatedRes.label).toBe("1 failed");

    const unrelatedHtml = renderToStaticMarkup(
      <ToolFold
        tools={unrelatedFollowup}
        defaultCollapsed
        turnState="finished"
        checksStatus="passed"
      />,
    );
    expect(unrelatedHtml).toContain("data-tools-failed");
    expect(unrelatedHtml).toContain("1 failed");
    expect(unrelatedHtml).not.toContain("data-tools-recovered");

    // Passing checks with a final failed tool call -> MUST stay red "1 failed"!
    const finalFailed = [
      mkTool("c1", "exec", true, undefined, "npm test"),
      mkTool("c2", "edit", false, undefined, "math.js"),
    ];
    const finalRes = classifyToolFailures(finalFailed, {
      turnState: "finished",
      checksStatus: "passed",
    });
    expect(finalRes.kind).toBe("failed");
    expect(finalRes.failedCount).toBe(1);
    expect(finalRes.label).toBe("1 failed");

    // Mixed turn: 1 recovered edit on math.js + 1 unrecovered write on other.js -> shows both 1 failed (red) and 1 retried.
    const mixed = [
      mkTool("c1", "edit", false, undefined, "math.js"),
      mkTool("c2", "edit", true, undefined, "math.js"),
      mkTool("c3", "write", false, undefined, "other.js"),
    ];
    const mixedRes = classifyToolFailures(mixed, {
      turnState: "finished",
      checksStatus: "none",
    });
    expect(mixedRes.kind).toBe("failed");
    expect(mixedRes.failedCount).toBe(1);
    expect(mixedRes.recoveredCount).toBe(1);
    expect(mixedRes.label).toBe("1 failed · 1 retried");

    // Failed turn or failing checks or running turn -> red "2 failed"!
    for (const opts of [
      { turnState: "error" as const, checksStatus: "none" as const },
      { turnState: "running" as const, checksStatus: "none" as const },
      { turnState: "finished" as const, checksStatus: "failed" as const },
    ]) {
      const unresolved = classifyToolFailures(retriedTools, opts);
      expect(unresolved.kind).toBe("failed");
      expect(unresolved.label).toBe("2 failed");
    }

    // Policy-denied tool is never downplayed as "retried", even if a later call succeeds.
    const deniedTools = [
      mkTool("c1", "edit", false, "policy", "math.js"),
      mkTool("c2", "edit", true, undefined, "math.js"),
    ];
    expect(
      classifyToolFailures(deniedTools, { turnState: "finished", checksStatus: "passed" }).kind,
    ).toBe("failed");

    // Exact target identity: do NOT collapse internal whitespace when comparing retry targets.
    const whitespaceMismatchEvidence = [
      mkTool("c1", "read", false, undefined, "a  b.txt"),
      mkTool("c2", "read", true, undefined, "a b.txt"),
    ];
    const wsEvRes = classifyToolFailures(whitespaceMismatchEvidence, {
      turnState: "finished",
      checksStatus: "passed",
    });
    expect(wsEvRes.kind).toBe("failed");
    expect(wsEvRes.failedCount).toBe(1);
    expect(wsEvRes.recoveredCount).toBe(0);
    expect(wsEvRes.label).toBe("1 failed");

    // Same exact-whitespace preservation when target comes from args_excerpt without evidence.path.
    const whitespaceMismatchArgsOnly: ToolLine[] = [
      {
        call_id: "c1",
        tool: "read",
        args_excerpt: JSON.stringify({ path: "a  b.txt" }),
        end: { ok: false, duration_ms: 50, evidence: { summary: "ENOENT" } },
      },
      {
        call_id: "c2",
        tool: "read",
        args_excerpt: JSON.stringify({ path: "a b.txt" }),
        end: { ok: true, duration_ms: 50, evidence: { summary: "ok" } },
      },
    ];
    const wsArgsRes = classifyToolFailures(whitespaceMismatchArgsOnly, {
      turnState: "finished",
      checksStatus: "passed",
    });
    expect(wsArgsRes.kind).toBe("failed");
    expect(wsArgsRes.failedCount).toBe(1);
    expect(wsArgsRes.recoveredCount).toBe(0);
    expect(wsArgsRes.label).toBe("1 failed");

    // Truncated/invalid JSON with a complete quoted path still preserves exact whitespace:
    // matching exact path -> 1 retried, mismatched whitespace -> stays 1 failed.
    const completePathBeforeTruncRetry: ToolLine[] = [
      {
        call_id: "c1",
        tool: "read",
        args_excerpt: '{"path":"a  b.txt","extra":"trunc',
        end: { ok: false, duration_ms: 50, evidence: { summary: "ENOENT" } },
      },
      {
        call_id: "c2",
        tool: "read",
        args_excerpt: '{"path":"a  b.txt","extra":"ok"}',
        end: { ok: true, duration_ms: 50, evidence: { summary: "ok" } },
      },
    ];
    const wsCompleteRetryRes = classifyToolFailures(completePathBeforeTruncRetry, {
      turnState: "finished",
      checksStatus: "passed",
    });
    expect(wsCompleteRetryRes.kind).toBe("recovered");
    expect(wsCompleteRetryRes.failedCount).toBe(0);
    expect(wsCompleteRetryRes.recoveredCount).toBe(1);
    expect(wsCompleteRetryRes.label).toBe("1 retried");

    const whitespaceMismatchTruncated: ToolLine[] = [
      {
        call_id: "c1",
        tool: "read",
        args_excerpt: '{"path":"a  b.txt","extra":"trunc',
        end: { ok: false, duration_ms: 50, evidence: { summary: "ENOENT" } },
      },
      {
        call_id: "c2",
        tool: "read",
        args_excerpt: '{"path":"a b.txt","extra":"ok"}',
        end: { ok: true, duration_ms: 50, evidence: { summary: "ok" } },
      },
    ];
    const wsTruncRes = classifyToolFailures(whitespaceMismatchTruncated, {
      turnState: "finished",
      checksStatus: "passed",
    });
    expect(wsTruncRes.kind).toBe("failed");
    expect(wsTruncRes.failedCount).toBe(1);
    expect(wsTruncRes.recoveredCount).toBe(0);
    expect(wsTruncRes.label).toBe("1 failed");

    // JSON truncated mid-target (before closing quote) MUST return null and never falsely match as retried.
    const truncatedMidTarget: ToolLine[] = [
      {
        call_id: "c1",
        tool: "read",
        args_excerpt: '{"path":"a  ',
        end: { ok: false, duration_ms: 50, evidence: { summary: "ENOENT" } },
      },
      {
        call_id: "c2",
        tool: "read",
        args_excerpt: '{"path":"a ',
        end: { ok: true, duration_ms: 50, evidence: { summary: "ok" } },
      },
    ];
    const midTruncRes = classifyToolFailures(truncatedMidTarget, {
      turnState: "finished",
      checksStatus: "passed",
    });
    expect(midTruncRes.kind).toBe("failed");
    expect(midTruncRes.failedCount).toBe(1);
    expect(midTruncRes.recoveredCount).toBe(0);
    expect(midTruncRes.label).toBe("1 failed");

    // When a higher-priority key ("path") is present but truncated, MUST return null and NOT fall through to lower-priority key ("name").
    const truncatedHigherPriorityKey: ToolLine[] = [
      {
        call_id: "c1",
        tool: "read",
        args_excerpt: '{"name":"same","path":"a',
        end: { ok: false, duration_ms: 50, evidence: { summary: "ENOENT" } },
      },
      {
        call_id: "c2",
        tool: "read",
        args_excerpt: '{"name":"same","path":"b',
        end: { ok: true, duration_ms: 50, evidence: { summary: "ok" } },
      },
    ];
    const hpTruncRes = classifyToolFailures(truncatedHigherPriorityKey, {
      turnState: "finished",
      checksStatus: "passed",
    });
    expect(hpTruncRes.kind).toBe("failed");
    expect(hpTruncRes.failedCount).toBe(1);
    expect(hpTruncRes.recoveredCount).toBe(0);
    expect(hpTruncRes.label).toBe("1 failed");
  });

  it("hides Voice offline chip when idle in compact composers, but keeps active recording/speaking controls visible", () => {
    expect(
      shouldHideOfflineVoice({ available: false, hasMic: true, hideWhenOffline: true }),
    ).toBe(true);
    expect(
      shouldHideOfflineVoice({
        available: false,
        hasMic: true,
        hideWhenOffline: true,
        isActive: true,
      }),
    ).toBe(false);
    expect(
      shouldHideOfflineVoice({ available: true, hasMic: true, hideWhenOffline: true }),
    ).toBe(false);
    expect(
      shouldHideOfflineVoice({ available: false, hasMic: true, hideWhenOffline: false }),
    ).toBe(false);

    // Active TTS playback keeps Stop speaking visible even if voice status transiently flips offline.
    const speakingWhileOfflineHtml = renderToStaticMarkup(
      <VoiceStatusContext.Provider
        value={{
          status: { available: false, reason: "offline" },
          speed: 1.15,
          setSpeed: () => {},
        }}
      >
        <VoiceControls
          compact
          hideWhenOffline
          autoSpeak={false}
          onToggleAutoSpeak={() => {}}
          speaking={true}
          onStopSpeaking={() => {}}
          onTranscript={() => {}}
        />
      </VoiceStatusContext.Provider>,
    );
    expect(speakingWhileOfflineHtml).toContain("Stop speaking");
    expect(speakingWhileOfflineHtml).not.toContain("Voice offline");

    const offlineCompactHtml = renderToStaticMarkup(
      <VoiceStatusContext.Provider
        value={{
          status: { available: false, reason: "offline" },
          speed: 1.15,
          setSpeed: () => {},
        }}
      >
        <VoiceControls
          compact
          hideWhenOffline
          autoSpeak={false}
          onToggleAutoSpeak={() => {}}
          speaking={false}
          onStopSpeaking={() => {}}
          onTranscript={() => {}}
        />
      </VoiceStatusContext.Provider>,
    );
    expect(offlineCompactHtml).toBe("");
    expect(offlineCompactHtml).not.toContain("Voice offline");

    // Explicit opt-out still shows offline chip on non-compact surfaces.
    const offlineFullHtml = renderToStaticMarkup(
      <VoiceStatusContext.Provider
        value={{
          status: { available: false, reason: "offline" },
          speed: 1.15,
          setSpeed: () => {},
        }}
      >
        <VoiceControls
          autoSpeak={false}
          onToggleAutoSpeak={() => {}}
          speaking={false}
          onStopSpeaking={() => {}}
          onTranscript={() => {}}
        />
      </VoiceStatusContext.Provider>,
    );
    expect(offlineFullHtml).toContain("Voice offline");
  });

  it("removes raw wb/* slug & jargon from ThreadIntro and avoids duplicating model in turn-meta when TurnReceipt is shown", () => {
    expect(SESSION_MODES.find((m) => m.value === "standard")?.hint).toBe(
      "asks before editing files",
    );
    expect(formatSessionModeSummary("standard")).toEqual({
      label: "Standard",
      hint: "asks before editing files",
    });

    const introHtml = renderToStaticMarkup(
      <ThreadIntro thread={makeThread()} readOnly={false} harnessLabel="Native" />,
    );
    expect(introHtml).not.toContain("wb/p_1_766ceee6/t_polish_1");
    expect(introHtml).not.toContain("file edits are held");
    expect(introHtml).toContain("Standard");
    expect(introHtml).toContain("asks before editing files");
    // Does not duplicate "Isolated worktree · based on main" (which lives in Composer).
    expect(introHtml).not.toContain("based on");

    // Completed turn with TurnReceipt omits redundant model in .turn-meta.
    const turn: TurnView = {
      id: "u_polish_1",
      session_id: "s_1",
      endpoint_id: "e_1",
      model: "qwen3.5-35b-a3b-iq4_xs",
      effort: null,
      access_mode: "standard",
      state: "finished",
      started_at: "2026-12-13T20:00:00Z",
      finished_at: "2026-12-13T20:00:14Z",
      tool_lines: [
        {
          ts: "2026-12-13T20:00:01Z",
          kind: "tool_start",
          payload: { call_id: "c1", tool: "edit", args_excerpt: '{"path":"src/math.js"}' },
        },
        {
          ts: "2026-12-13T20:00:02Z",
          kind: "tool_end",
          payload: {
            call_id: "c1",
            tool: "edit",
            ok: false,
            duration_ms: 120,
            evidence: { summary: "mismatch", path: "src/math.js" },
          },
        },
        {
          ts: "2026-12-13T20:00:03Z",
          kind: "tool_start",
          payload: { call_id: "c2", tool: "edit", args_excerpt: '{"path":"src/math.js"}' },
        },
        {
          ts: "2026-12-13T20:00:04Z",
          kind: "tool_end",
          payload: {
            call_id: "c2",
            tool: "edit",
            ok: true,
            duration_ms: 180,
            evidence: { summary: "edited src/math.js", path: "src/math.js" },
          },
        },
      ],
      receipt: sampleReceipt,
    };
    const turnHtml = renderToStaticMarkup(
      <TurnBlock
        threadId="t_polish_1"
        turn={turn}
        messages={[
          {
            id: "m1",
            turn_id: turn.id,
            role: "user",
            text: "Fix math",
            attachments: [],
            created_at: "2026-12-13T20:00:00Z",
          },
          {
            id: "m2",
            turn_id: turn.id,
            role: "assistant",
            text: "Done.",
            attachments: [],
            created_at: "2026-12-13T20:00:14Z",
          },
        ]}
        artifacts={[]}
        harnesses={null}
        reviewDrawerOpen={false}
        onReviewChanges={() => {}}
        onDeleteArtifact={() => {}}
      />,
    );
    expect(turnHtml).toContain("1 retried");
    expect(turnHtml).not.toContain("1 failed");
    expect(turnHtml).toContain("data-receipt-model");
    const metaStart = turnHtml.indexOf("turn-meta");
    expect(metaStart).toBeGreaterThan(-1);
    expect(turnHtml.slice(metaStart)).not.toContain("qwen3.5-35b-a3b-iq4_xs");

    // Turn WITHOUT a receipt still renders turn.model in .turn-meta.
    const noReceiptHtml = renderToStaticMarkup(
      <TurnBlock
        threadId="t_polish_1"
        turn={{ ...turn, receipt: undefined }}
        messages={[
          {
            id: "m1",
            turn_id: turn.id,
            role: "user",
            text: "Explain this",
            attachments: [],
            created_at: "2026-12-13T20:00:00Z",
          },
          {
            id: "m2",
            turn_id: turn.id,
            role: "assistant",
            text: "Here is how it works.",
            attachments: [],
            created_at: "2026-12-13T20:00:14Z",
          },
        ]}
        artifacts={[]}
        harnesses={null}
        onDeleteArtifact={() => {}}
      />,
    );
    const noReceiptMeta = noReceiptHtml.slice(noReceiptHtml.indexOf("turn-meta"));
    expect(noReceiptMeta).toContain("qwen3.5-35b-a3b-iq4_xs");
  });
});
