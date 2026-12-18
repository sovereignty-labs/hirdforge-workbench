// Unit & behavioral tests for Wave 3.7 PR 1 — Interactive Worktree Review Drawer.

import { act, useLayoutEffect, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import appSource from "./App.tsx?raw";
import { Composer, useComposerInsertQueue } from "./Composer";
import composerSource from "./Composer.tsx?raw";
import { saveDraft } from "./draftStorage";
import diffViewerSource from "./DiffViewer.tsx?raw";
import gitPanelSource from "./GitPanel.tsx?raw";
import themeCss from "./theme.css?raw";
import packageJsonRaw from "../package.json?raw";
import { api, ApiError, type Diff, type DiffContextResponse, type Project, type Thread } from "./api";
import {
  createContextExpansionController,
  DiffViewer,
  formatAskReference,
  insertReferenceIntoDraft,
  isTerminalContextError,
  LARGE_FILE_DIFF_LINE_THRESHOLD,
  nextFileIndex,
  shouldAutoCollapseFile,
  shouldHandleDiffNavKey,
} from "./DiffViewer";
import { clearDiffCacheForTest, GitPanel } from "./GitPanel";
import {
  applyComposerInsertForThread,
  clampWorktreeDrawerWidth,
  DEFAULT_WORKTREE_DRAWER_WIDTH,
  formatAheadBehindLabel,
  formatWorktreeIdentity,
  loadWorktreeDrawerWidth,
  saveWorktreeDrawerWidth,
  selectComposerInsertForThread,
  WORKTREE_DRAWER_WIDTH_KEY,
  type ComposerInsertRequest,
  type DiffNavigationRequest,
} from "./gitPanelShared";
import { parseStructuredDiffFiles, parseUnifiedDiff } from "./unifiedDiff";

function makeThread(overrides: Partial<Thread> = {}): Thread {
  return {
    id: "t_review_1",
    project_id: "p_1",
    title: "Refactor math utilities",
    branch: "feat/wave37-worktree-review-drawer",
    base_branch: "main",
    worktree_path: "/tmp/wt/t_review_1",
    workspace_ownership: "owned",
    created_at: "2026-12-13T00:00:00Z",
    archived_at: null,
    session: null,
    ...overrides,
  };
}

function makeScopedDiff(overrides: Partial<Diff> = {}): Diff {
  return {
    thread_id: "t_review_1",
    branch: "feat/wave37-worktree-review-drawer",
    base_branch: "main",
    base_ref: "origin/main",
    staged: "",
    unstaged: "",
    untracked: "",
    ahead_commits: 2,
    ahead: 2,
    behind: 1,
    scope: "all",
    all_count: 2,
    uncommitted_count: 1,
    total_files: 2,
    files: [
      {
        path: "src/math.js",
        status: "M",
        additions: 2,
        deletions: 1,
        binary: false,
        truncated: false,
        diff: [
          "diff --git a/src/math.js b/src/math.js",
          "--- a/src/math.js",
          "+++ b/src/math.js",
          "@@ -10,3 +10,4 @@ export function add(a, b)",
          " export function add(a, b) {",
          "-  return rawAdd(a, b);",
          "+  return Number(a) + Number(b);",
          " }",
          "+export const MATH_VERSION = 2;",
        ].join("\n"),
      },
      {
        path: "src/math.test.js",
        status: "A",
        additions: 3,
        deletions: 0,
        binary: false,
        truncated: false,
        diff: [
          "diff --git a/src/math.test.js b/src/math.test.js",
          "new file mode 100644",
          "--- /dev/null",
          "+++ b/src/math.test.js",
          "@@ -0,0 +1,3 @@",
          "+import { add } from './math.js';",
          "+console.assert(add(2, 3) === 5);",
          "+console.assert(add('2', 3) === 5);",
        ].join("\n"),
      },
    ],
    ...overrides,
  };
}

// --- WCAG 2.1 sRGB alpha-compositing & contrast calculation helpers ----------

type RGB = [number, number, number];

function parseHexRgb(hex: string): RGB {
  const clean = hex.trim().replace(/^#/, "");
  return [
    Number.parseInt(clean.slice(0, 2), 16),
    Number.parseInt(clean.slice(2, 4), 16),
    Number.parseInt(clean.slice(4, 6), 16),
  ];
}

function parseRgba(expr: string): { rgb: RGB; alpha: number } {
  const m = expr.match(
    /rgba?\(\s*([0-9.]+)\s*,\s*([0-9.]+)\s*,\s*([0-9.]+)(?:\s*,\s*([0-9.]+))?\s*\)/,
  );
  if (!m) throw new Error(`Cannot parse rgba color: ${expr}`);
  return {
    rgb: [Number(m[1]), Number(m[2]), Number(m[3])],
    alpha: m[4] !== undefined ? Number(m[4]) : 1,
  };
}

function compositeOver(fg: RGB, alpha: number, bg: RGB): RGB {
  return [
    fg[0] * alpha + bg[0] * (1 - alpha),
    fg[1] * alpha + bg[1] * (1 - alpha),
    fg[2] * alpha + bg[2] * (1 - alpha),
  ];
}

function relativeLuminance([r, g, b]: RGB): number {
  const lin = (c: number) => {
    const s = c / 255;
    return s <= 0.03928 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
  };
  return 0.2126 * lin(r) + 0.7152 * lin(g) + 0.0722 * lin(b);
}

function contrastRatio(c1: RGB, c2: RGB): number {
  const l1 = relativeLuminance(c1);
  const l2 = relativeLuminance(c2);
  return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
}

function extractThemeBlockVars(css: string, selector: string): Record<string, string> {
  const start = css.indexOf(`${selector} {`);
  if (start === -1) throw new Error(`Missing CSS block for ${selector}`);
  const openBrace = css.indexOf("{", start);
  const closeBrace = css.indexOf("}", openBrace);
  const body = css.slice(openBrace + 1, closeBrace);
  const vars: Record<string, string> = {};
  for (const match of body.matchAll(/(--[a-z0-9-]+)\s*:\s*([^;]+);/gi)) {
    vars[match[1]!] = match[2]!.trim();
  }
  return vars;
}

describe("Wave 3.7 PR 1 — Dependency hygiene & WCAG AA composited contrast", () => {
  it("adds ZERO new frontend runtime dependencies to web/package.json", () => {
    const pkg = JSON.parse(packageJsonRaw) as { dependencies: Record<string, string> };
    expect(Object.keys(pkg.dependencies).sort()).toEqual(["react", "react-dom"]);
  });

  it("achieves >= 4.5:1 WCAG AA contrast for every syntax & gutter token over all composited diff backgrounds in BOTH Dark and Light themes", () => {
    for (const selector of [':root[data-theme="dark"]', ':root[data-theme="light"]']) {
      const vars = extractThemeBlockVars(themeCss, selector);
      const ground = parseHexRgb(vars["--ground"]!);
      const text = parseHexRgb(vars["--text"]!);
      const addBg = parseRgba(vars["--diff-add-bg"]!);
      const delBg = parseRgba(vars["--diff-del-bg"]!);
      const addInline = parseRgba(vars["--diff-add-inline"]!);
      const delInline = parseRgba(vars["--diff-del-inline"]!);
      const addGutter = parseRgba(vars["--diff-add-gutter"]!);
      const delGutter = parseRgba(vars["--diff-del-gutter"]!);

      const compAdd = compositeOver(addBg.rgb, addBg.alpha, ground);
      const compDel = compositeOver(delBg.rgb, delBg.alpha, ground);
      const compAddInline = compositeOver(addInline.rgb, addInline.alpha, compAdd);
      const compDelInline = compositeOver(delInline.rgb, delInline.alpha, compDel);

      const backgrounds: Record<string, RGB> = {
        unchanged: ground,
        add: compAdd,
        del: compDel,
        addInline: compAddInline,
        delInline: compDelInline,
      };

      const tokenVars = [
        "--tok-kw",
        "--tok-fn",
        "--tok-str",
        "--tok-num",
        "--tok-cm",
        "--tok-type",
      ] as const;

      const foregrounds: Record<string, RGB> = { defaultText: text };
      for (const tok of tokenVars) {
        foregrounds[tok] = parseHexRgb(vars[tok]!);
      }

      for (const [fgName, fgRgb] of Object.entries(foregrounds)) {
        for (const [bgName, bgRgb] of Object.entries(backgrounds)) {
          const ratio = contrastRatio(fgRgb, bgRgb);
          expect(
            ratio,
            `${selector} ${fgName} on ${bgName} contrast=${ratio.toFixed(2)}`,
          ).toBeGreaterThanOrEqual(4.5);
        }
      }

      // Line-number gutter contrast across unchanged, add-gutter, and del-gutter
      const gutterFg = parseHexRgb(vars["--diff-gutter-text"]!);
      for (const [bgName, bgRgb] of Object.entries({
        unchanged: ground,
        addGutter: compositeOver(addGutter.rgb, addGutter.alpha, ground),
        delGutter: compositeOver(delGutter.rgb, delGutter.alpha, ground),
      })) {
        const ratio = contrastRatio(gutterFg, bgRgb);
        expect(
          ratio,
          `${selector} --diff-gutter-text on ${bgName} contrast=${ratio.toFixed(2)}`,
        ).toBeGreaterThanOrEqual(4.5);
      }
    }
    expect(themeCss).toContain("font-size: var(--fs-12-5)");
  });
});

describe("Worktree Review Drawer — header, subbar, E2E compatibility selectors, and base warnings", () => {
  it("renders tight 1-row header, lens/view toggles, compact footer with merge-to-base and worktree path", () => {
    const html = renderToStaticMarkup(
      <GitPanel
        thread={makeThread()}
        liveNonce="live:0"
        initialDiff={makeScopedDiff()}
        onToggleExpand={() => {}}
        onClose={() => {}}
        onAskCode={() => {}}
        onError={() => {}}
      />,
    );

    expect(html).toContain("data-wt-header");
    expect(html).toContain("Isolated");
    expect(html).toContain("feat/wave37-worktree-review-drawer");
    expect(html).toContain("2 ahead · 1 behind origin/main");
    expect(html).toContain("data-git-expand-toggle");
    expect(html).toContain("data-git-close");

    // Lens & View subbar
    expect(html).toContain('data-diff-scope="all"');
    expect(html).toContain('aria-selected="true"');
    expect(html).toContain('data-diff-scope="uncommitted"');
    expect(html).toContain("data-diff-count-all");
    expect(html).toContain("data-diff-count-uncommitted");
    expect(html).toContain('data-diff-view="unified"');
    expect(html).toContain('data-diff-view="split"');

    // Both files visible & expanded immediately with syntax tokens, inline diff marks, context bar, and Ask buttons
    expect(html).toContain('data-diff-file="src/math.js"');
    expect(html).toContain('data-diff-file="src/math.test.js"');
    expect(html).toContain("data-diff-unified-table");
    expect(html).toContain("dv-inline-add");
    expect(html).toContain("dv-inline-del");
    expect(html).toContain("tok-kw");
    expect(html).toContain("Show 9 unchanged lines");
    expect(html).toContain("data-diff-ask-file");
    expect(html).toContain("data-diff-ask-hunk");

    // Compact footer actions & E2E-required selectors
    expect(html).toContain("data-git-commit-toggle");
    expect(html).toContain("data-update-from-base");
    expect(html).toContain("data-merge-to-base");
    expect(html).toContain("data-git-publish-toggle");
    expect(html).toContain("/tmp/wt/t_review_1");
  });

  it("emits [data-diff-untracked] without [data-diff-staged] in All changes when untracked files exist (E2E shell contract)", () => {
    const untrackedOnly = makeScopedDiff({
      scope: "all",
      all_count: 1,
      uncommitted_count: 1,
      files: [
        {
          path: "notes/hello.txt",
          status: "?",
          additions: 1,
          deletions: 0,
          binary: false,
          truncated: false,
          diff: "diff --git a/notes/hello.txt b/notes/hello.txt\nnew file mode 100644\n--- /dev/null\n+++ b/notes/hello.txt\n@@ -0,0 +1,1 @@\n+hello\n",
        },
      ],
    });
    const html = renderToStaticMarkup(
      <GitPanel
        thread={makeThread()}
        liveNonce="live:0"
        initialDiff={untrackedOnly}
        onError={() => {}}
      />,
    );
    expect(html).toContain("data-diff-card");
    expect(html).toContain("data-diff-ahead");
    expect(html).toContain("data-diff-untracked");
    expect(html).toContain("notes/hello.txt");
    expect(html).not.toContain("data-diff-staged");
  });

  it("renders Split view table cleanly when viewMode is split", () => {
    const html = renderToStaticMarkup(
      <GitPanel
        thread={makeThread()}
        liveNonce="live:0"
        initialDiff={makeScopedDiff()}
        initialViewMode="split"
        onError={() => {}}
      />,
    );
    expect(html).toContain('data-diff-view-mode="split"');
    expect(html).toContain("data-diff-split-table");
    expect(html).toContain("dv-split-row");
  });

  it("renders Uncommitted lens with staged/unstaged/untracked groups and pills", () => {
    const uncommittedDiff = makeScopedDiff({
      scope: "uncommitted",
      files: [
        {
          path: "src/staged.ts",
          status: "M",
          section: "staged",
          additions: 1,
          deletions: 0,
          binary: false,
          truncated: false,
          diff: "diff --git a/src/staged.ts b/src/staged.ts\n--- a/src/staged.ts\n+++ b/src/staged.ts\n@@ -1,1 +1,2 @@\n a\n+b\n",
        },
        {
          path: "draft.md",
          status: "?",
          section: "untracked",
          additions: 1,
          deletions: 0,
          binary: false,
          truncated: false,
          diff: "diff --git a/draft.md b/draft.md\nnew file mode 100644\n--- /dev/null\n+++ b/draft.md\n@@ -0,0 +1,1 @@\n+# draft\n",
        },
      ],
    });
    const html = renderToStaticMarkup(
      <GitPanel
        thread={makeThread()}
        liveNonce="live:0"
        initialScope="uncommitted"
        initialDiff={uncommittedDiff}
        onError={() => {}}
      />,
    );
    expect(html).toContain("data-diff-staged");
    expect(html).toContain("data-diff-untracked");
    expect(html).toContain('data-diff-section-pill="staged"');
    expect(html).toContain('data-diff-section-pill="untracked"');
  });

  it("displays an explicit amber warning and never claims 'worktree matches base' when base comparison is unavailable", () => {
    const unavailable = makeScopedDiff({
      files: [],
      all_count: 0,
      uncommitted_count: 0,
      base_unavailable: true,
      comparison_warning: 'Base branch "deleted-main" could not be resolved — showing uncommitted changes only.',
    });
    const html = renderToStaticMarkup(
      <GitPanel
        thread={makeThread()}
        liveNonce="live:0"
        initialDiff={unavailable}
        onError={() => {}}
      />,
    );
    expect(html).toContain("data-diff-base-warning");
    expect(html).toContain("showing uncommitted changes only");
    expect(html).not.toContain("worktree matches base");
  });

  it("keeps worktree identity consistent and never displays conflicting labels for wb/* branches", () => {
    const internal = formatWorktreeIdentity(
      makeThread({ branch: "wb/p_1_766ceee6/t_877_64ed633d", base_branch: "main" }),
    );
    expect(internal.primary).toBe("Isolated worktree");
    expect(internal.branch).toBeNull();

    const custom = formatWorktreeIdentity(
      makeThread({ branch: "feat/review-drawer", base_branch: "main" }),
    );
    expect(custom.primary).toBe("Isolated");
    expect(custom.branch).toBe("feat/review-drawer");

    expect(formatAheadBehindLabel(3, 1, "main")).toBe("3 ahead · 1 behind main");
  });
});

describe("DiffViewer — auto-collapse >400 lines, binary/truncated notices, keyboard nav", () => {
  it("auto-collapses files exceeding 400 diff lines with an instant Expand file toggle", () => {
    const manyLines = Array.from({ length: LARGE_FILE_DIFF_LINE_THRESHOLD + 5 }, (_, i) => `+line ${i + 1}`).join("\n");
    const bigRaw = [
      "diff --git a/big.generated.ts b/big.generated.ts",
      "new file mode 100644",
      "--- /dev/null",
      "+++ b/big.generated.ts",
      `@@ -0,0 +1,${LARGE_FILE_DIFF_LINE_THRESHOLD + 5} @@`,
      manyLines,
    ].join("\n");
    const files = parseUnifiedDiff(bigRaw);
    expect(shouldAutoCollapseFile(files[0]!)).toBe(true);

    const html = renderToStaticMarkup(
      <DiffViewer threadId="t_1" files={files} viewMode="unified" scope="all" />,
    );
    expect(html).toContain('data-diff-file-collapsed="true"');
    expect(html).toContain("data-diff-auto-collapsed");
    expect(html).toContain("Expand file");
    expect(html).not.toContain("data-diff-unified-table");
  });

  it("renders binary and truncated notices cleanly", () => {
    const files = parseStructuredDiffFiles([
      {
        path: "logo.png",
        status: "A",
        additions: 0,
        deletions: 0,
        binary: true,
        truncated: false,
        diff: "",
      },
      {
        path: "gen.js",
        status: "M",
        additions: 200,
        deletions: 1,
        binary: false,
        truncated: true,
        diff: "diff --git a/gen.js b/gen.js\n--- a/gen.js\n+++ b/gen.js\n@@ -1,1 +1,2 @@\n a\n+b\n",
      },
    ]);
    const html = renderToStaticMarkup(
      <DiffViewer threadId="t_1" files={files} viewMode="unified" scope="all" truncated />,
    );
    expect(html).toContain("data-diff-response-truncated");
    expect(html).toContain("data-diff-binary");
    expect(html).toContain("data-diff-truncated");
  });

  it("handles j/k keyboard navigation without hijacking typing in inputs/textareas", () => {
    expect(shouldHandleDiffNavKey({ key: "j" })).toBe("next");
    expect(shouldHandleDiffNavKey({ key: "k" })).toBe("prev");
    expect(shouldHandleDiffNavKey({ key: "j", ctrlKey: true })).toBeNull();
    expect(shouldHandleDiffNavKey({ key: "k", metaKey: true })).toBeNull();
    expect(shouldHandleDiffNavKey({ key: "j", target: { tagName: "INPUT" } })).toBeNull();
    expect(shouldHandleDiffNavKey({ key: "k", target: { tagName: "TEXTAREA" } })).toBeNull();
    expect(shouldHandleDiffNavKey({ key: "j", target: { isContentEditable: true } })).toBeNull();

    expect(nextFileIndex(-1, "next", 3)).toBe(0);
    expect(nextFileIndex(0, "next", 3)).toBe(1);
    expect(nextFileIndex(2, "next", 3)).toBe(2);
    expect(nextFileIndex(2, "prev", 3)).toBe(1);
    expect(nextFileIndex(0, "prev", 3)).toBe(0);
    expect(nextFileIndex(-1, "prev", 3)).toBe(2);
  });
});

describe("Behavioral: diff refresh clears expanded context and drops late pre-refresh responses", () => {
  it("forwards section=staged, clears expanded context on diffGeneration bump, aborts in-flight fetch, and ignores late resolutions", async () => {
    const snapshots: { epochKey: string; gaps: Record<string, unknown> }[] = [];
    const ctrl = createContextExpansionController(
      { threadId: "t_1", scope: "uncommitted", diffGeneration: 1 },
      (next) => snapshots.push(next),
    );

    // 1. Expand staged gap and verify section="staged" is passed through.
    const calls: { file: string; start: number; end: number; section?: string }[] = [];
    await ctrl.expand(
      "src/dual.ts",
      "staged",
      "staged:src/dual.ts#0:0",
      { newStart: 1, newEnd: 3, oldStart: 1, count: 3 },
      async (params) => {
        calls.push(params);
        return {
          file: params.file,
          start: 1,
          end: 3,
          total_lines: 15,
          lines: [
            { line: 1, text: "index line 1" },
            { line: 2, text: "index line 2" },
            { line: 3, text: "index line 3" },
          ],
        };
      },
    );
    expect(calls[0]).toEqual({ file: "src/dual.ts", start: 1, end: 3, section: "staged" });
    expect(ctrl.getState()["staged:src/dual.ts#0:0"]?.lines).toHaveLength(3);

    // 2. Start a slow in-flight request that does NOT reject on abort, then refresh diff (generation 2).
    let resolveLate!: (v: DiffContextResponse) => void;
    let capturedSignal: AbortSignal | undefined;
    const latePromise = ctrl.expand(
      "src/other.ts",
      "unstaged",
      "unstaged:src/other.ts#1:0",
      { newStart: 1, newEnd: 2, oldStart: 1, count: 2 },
      async (_params, opts) => {
        capturedSignal = opts?.signal;
        return new Promise<DiffContextResponse>((resolve) => {
          resolveLate = resolve;
        });
      },
    );

    expect(capturedSignal?.aborted).toBe(false);

    // Trigger refresh (diffGeneration 1 -> 2): clears all expanded context and aborts in-flight fetch.
    ctrl.reset({ threadId: "t_1", scope: "uncommitted", diffGeneration: 2 });
    expect(capturedSignal?.aborted).toBe(true);
    expect(ctrl.getState()).toEqual({});

    // Resolve the late pre-refresh response AFTER refresh — must be completely ignored!
    resolveLate({
      file: "src/other.ts",
      start: 1,
      end: 2,
      total_lines: 10,
      lines: [
        { line: 1, text: "STALE_PRE_REFRESH_LINE" },
        { line: 2, text: "STALE_PRE_REFRESH_LINE_2" },
      ],
    });
    await latePromise;

    expect(ctrl.getState()).toEqual({});
    ctrl.dispose();
  });
});

describe("Behavioral: Ask ↗ cross-thread isolation, tiled Composer routing, and zero auto-sends", () => {
  it("formats concise @path and @path:start-end references and preserves existing drafts", () => {
    expect(formatAskReference("src/math.js")).toBe("@src/math.js ");
    expect(formatAskReference("src/math.js", { start: 10, end: 24 })).toBe("@src/math.js:10-24 ");
    expect(formatAskReference("src/math.js", { start: 12, end: 12 })).toBe("@src/math.js:12 ");

    expect(insertReferenceIntoDraft("", "@src/math.js ")).toBe("@src/math.js ");
    expect(insertReferenceIntoDraft("Please review", "@src/math.js:10-14 ")).toBe(
      "Please review @src/math.js:10-14 ",
    );
    expect(insertReferenceIntoDraft("Check ", "@src/math.js ")).toBe("Check @src/math.js ");
  });

  it("consumes pending insertion once on originating thread, never contaminates another thread on switch or tiled mount, and never auto-sends", () => {
    const onSend = vi.fn();
    let pending: ComposerInsertRequest | null = {
      threadId: "t_alpha",
      nonce: 1,
      text: formatAskReference("src/math.js", { start: 10, end: 14 }),
    };
    const consume = (nonce: number) => {
      if (pending && pending.nonce === nonce) pending = null;
    };

    // 1. Tiled Composer for thread B receives null (strictly gated by threadId).
    const tiledForBeta = selectComposerInsertForThread(pending, "t_beta");
    expect(tiledForBeta).toBeNull();

    // Even if passed directly, thread B's Composer refuses thread A's request and preserves draft.
    const betaAttempt = applyComposerInsertForThread({
      threadId: "t_beta",
      currentDraft: "Beta existing draft",
      request: pending,
      lastAppliedNonce: 0,
      onConsume: consume,
    });
    expect(betaAttempt.applied).toBe(false);
    expect(betaAttempt.nextDraft).toBe("Beta existing draft");
    expect(pending).not.toBeNull();

    // 2. Originating thread A's Composer applies the insertion, preserves draft, and consumes pending state.
    const alphaSelected = selectComposerInsertForThread(pending, "t_alpha");
    expect(alphaSelected).not.toBeNull();
    const alphaApplied = applyComposerInsertForThread({
      threadId: "t_alpha",
      currentDraft: "Explain this change",
      request: alphaSelected,
      lastAppliedNonce: 0,
      onConsume: consume,
    });
    expect(alphaApplied.applied).toBe(true);
    expect(alphaApplied.nextDraft).toBe("Explain this change @src/math.js:10-14 ");
    expect(pending).toBeNull(); // Consumed — cannot replay on remount or thread switch!

    // 3. Switching back to thread B or remounting thread A after consumption never replays the insertion.
    const alphaRemount = applyComposerInsertForThread({
      threadId: "t_alpha",
      currentDraft: alphaApplied.nextDraft,
      request: selectComposerInsertForThread(pending, "t_alpha"),
      lastAppliedNonce: 0,
      onConsume: consume,
    });
    expect(alphaRemount.applied).toBe(false);
    expect(alphaRemount.nextDraft).toBe("Explain this change @src/math.js:10-14 ");

    // 4. Tiled Composer for thread B receives an insertion targeted at thread B cleanly.
    pending = {
      threadId: "t_beta",
      nonce: 2,
      text: formatAskReference("src/beta.ts"),
    };
    const tiledBetaApplied = applyComposerInsertForThread({
      threadId: "t_beta",
      currentDraft: "Beta existing draft",
      request: selectComposerInsertForThread(pending, "t_beta"),
      lastAppliedNonce: 0,
      onConsume: consume,
    });
    expect(tiledBetaApplied.applied).toBe(true);
    expect(tiledBetaApplied.nextDraft).toBe("Beta existing draft @src/beta.ts ");
    expect(pending).toBeNull();

    // Zero auto-sends across every path.
    expect(onSend).not.toHaveBeenCalled();
  });

  it("wires insertRequest + onConsumeInsert to BOTH single-stream ThreadView Composer and tiled AutotileGrid Composer without auto-sending", () => {
    const insertMatches = appSource.match(/onConsumeInsert=\{handleConsumeComposerInsert\}|onConsumeInsert=\{onConsumeComposerInsert\}/g) ?? [];
    expect(insertMatches.length).toBeGreaterThanOrEqual(2);
    expect(appSource).toContain("useComposerInsertQueue()");
    expect(appSource).toContain("insertForThread(thread.id)");
    expect(composerSource).toContain("applyComposerInsertForThread");
    expect(composerSource).toContain("onConsumeInsert?.(insertRequest.nonce)");

    // Verify Composer's insertRequest effect never calls onSend/submit.
    const idx = composerSource.indexOf("lastInsertNonceRef");
    expect(idx).toBeGreaterThan(-1);
    const insertBlock = composerSource.slice(idx, idx + 900);
    expect(insertBlock).not.toContain("onSend(");
    expect(insertBlock).not.toContain("submit(");

    expect(diffViewerSource).toContain("api.threadDiffContext");
    expect(gitPanelSource).toContain("diffGeneration={diffGeneration}");
  });
});

describe("Worktree drawer width persistence", () => {
  it("persists and clamps drawer width in localStorage safely", () => {
    const store = new Map<string, string>();
    const storage = {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => {
        store.set(k, v);
      },
    };
    expect(loadWorktreeDrawerWidth(storage)).toBe(DEFAULT_WORKTREE_DRAWER_WIDTH);
    saveWorktreeDrawerWidth(680, storage);
    expect(store.get(WORKTREE_DRAWER_WIDTH_KEY)).toBe("680");
    expect(loadWorktreeDrawerWidth(storage)).toBe(680);

    expect(clampWorktreeDrawerWidth(120, 1280)).toBe(380);
    expect(clampWorktreeDrawerWidth(5000, 1280)).toBe(1088);
  });
});

// --- Zero-dependency minimal DOM harness for real mounted React 19 tests -----

type MiniListener = (ev: MiniEvent) => void;

class MiniEvent {
  type: string;
  bubbles: boolean;
  cancelable: boolean;
  target: MiniNode | null = null;
  currentTarget: MiniNode | null = null;
  defaultPrevented = false;
  propagationStopped = false;
  constructor(type: string, opts?: { bubbles?: boolean; cancelable?: boolean }) {
    this.type = type;
    this.bubbles = opts?.bubbles ?? true;
    this.cancelable = opts?.cancelable ?? true;
  }
  preventDefault(): void {
    this.defaultPrevented = true;
  }
  stopPropagation(): void {
    this.propagationStopped = true;
  }
}

class MiniNode {
  nodeType: number;
  nodeName: string;
  ownerDocument: MiniDocument;
  parentNode: MiniNode | null = null;
  childNodes: MiniNode[] = [];
  protected _nodeValue: string | null = null;
  private listeners = new Map<string, Set<MiniListener>>();

  constructor(nodeType: number, nodeName: string, doc: MiniDocument) {
    this.nodeType = nodeType;
    this.nodeName = nodeName;
    this.ownerDocument = doc;
  }

  get firstChild(): MiniNode | null {
    return this.childNodes[0] ?? null;
  }
  get isConnected(): boolean {
    let cur: MiniNode | null = this;
    while (cur) {
      if (cur === this.ownerDocument) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  get lastChild(): MiniNode | null {
    return this.childNodes[this.childNodes.length - 1] ?? null;
  }
  get nextSibling(): MiniNode | null {
    if (!this.parentNode) return null;
    const idx = this.parentNode.childNodes.indexOf(this);
    return idx >= 0 ? (this.parentNode.childNodes[idx + 1] ?? null) : null;
  }
  get previousSibling(): MiniNode | null {
    if (!this.parentNode) return null;
    const idx = this.parentNode.childNodes.indexOf(this);
    return idx > 0 ? (this.parentNode.childNodes[idx - 1] ?? null) : null;
  }
  get nodeValue(): string | null {
    return this._nodeValue;
  }
  set nodeValue(v: string | null) {
    this._nodeValue = v;
  }
  get textContent(): string {
    if (this.nodeType === 3) return this._nodeValue ?? "";
    if (this.nodeType === 8) return "";
    return this.childNodes.map((c) => c.textContent).join("");
  }
  set textContent(v: string) {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    if (v !== "") {
      this.appendChild(this.ownerDocument.createTextNode(v));
    }
  }

  appendChild(child: MiniNode): MiniNode {
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }
  insertBefore(child: MiniNode, ref: MiniNode | null): MiniNode {
    if (!ref) return this.appendChild(child);
    if (child.parentNode) child.parentNode.removeChild(child);
    const idx = this.childNodes.indexOf(ref);
    if (idx === -1) return this.appendChild(child);
    child.parentNode = this;
    this.childNodes.splice(idx, 0, child);
    return child;
  }
  removeChild(child: MiniNode): MiniNode {
    const idx = this.childNodes.indexOf(child);
    if (idx >= 0) {
      this.childNodes.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }
  contains(other: MiniNode | null): boolean {
    let cur = other;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  addEventListener(type: string, fn: MiniListener): void {
    let set = this.listeners.get(type);
    if (!set) {
      set = new Set();
      this.listeners.set(type, set);
    }
    set.add(fn);
  }
  removeEventListener(type: string, fn: MiniListener): void {
    this.listeners.get(type)?.delete(fn);
  }
  dispatchEvent(ev: MiniEvent): boolean {
    ev.target = this;
    const path: MiniNode[] = [];
    let cur: MiniNode | null = this;
    while (cur) {
      path.push(cur);
      cur = cur.parentNode;
    }
    for (const node of path) {
      ev.currentTarget = node;
      const set = node.listeners.get(ev.type);
      if (set) {
        for (const fn of Array.from(set)) fn(ev);
      }
      if (!ev.bubbles || ev.propagationStopped) break;
    }
    return !ev.defaultPrevented;
  }
}

class MiniElement extends MiniNode {
  tagName: string;
  namespaceURI = "http://www.w3.org/1999/xhtml";
  style: Record<string, string> = {};
  dataset: Record<string, string> = {};
  attrs = new Map<string, string>();
  value = "";
  defaultValue = "";
  disabled = false;
  checked = false;
  tabIndex = 0;
  selectionStart = 0;
  selectionEnd = 0;
  scrollHeight = 54;
  clientHeight = 0;
  scrollTop = 0;
  rectOverride: (() => { top: number; bottom: number; left: number; right: number; width: number; height: number }) | null = null;

  constructor(tag: string, doc: MiniDocument) {
    super(1, tag.toUpperCase(), doc);
    this.tagName = tag.toUpperCase();
  }

  get className(): string {
    return this.attrs.get("class") ?? "";
  }
  set className(v: string) {
    this.attrs.set("class", v);
  }
  get id(): string {
    return this.attrs.get("id") ?? "";
  }
  set id(v: string) {
    this.attrs.set("id", v);
  }

  setAttribute(name: string, val: string): void {
    const s = String(val);
    this.attrs.set(name, s);
    if (name === "disabled") this.disabled = true;
    if (name === "value") this.value = s;
    if (name.startsWith("data-")) {
      const camel = name.slice(5).replace(/-([a-z])/g, (_, c: string) => c.toUpperCase());
      this.dataset[camel] = s;
    }
  }
  getAttribute(name: string): string | null {
    return this.attrs.has(name) ? (this.attrs.get(name) ?? "") : null;
  }
  removeAttribute(name: string): void {
    this.attrs.delete(name);
    if (name === "disabled") this.disabled = false;
  }
  hasAttribute(name: string): boolean {
    if (name === "disabled") return this.disabled;
    return this.attrs.has(name);
  }
  focus(): void {
    this.ownerDocument.activeElement = this;
  }
  blur(): void {
    if (this.ownerDocument.activeElement === this) {
      this.ownerDocument.activeElement = null;
    }
  }
  setSelectionRange(start: number, end: number): void {
    this.selectionStart = start;
    this.selectionEnd = end;
  }
  scrollIntoView(_opts?: ScrollIntoViewOptions): void {}
  getBoundingClientRect(): { top: number; bottom: number; left: number; right: number; width: number; height: number } {
    if (this.rectOverride) return this.rectOverride();
    return { top: 0, bottom: 0, left: 0, right: 0, width: 0, height: 0 };
  }
  click(): void {
    if (this.disabled) return;
    this.dispatchEvent(new MiniEvent("click", { bubbles: true, cancelable: true }));
  }
  querySelectorAll(selector: string): MiniElement[] {
    const out: MiniElement[] = [];
    const attrMatch = selector.match(/^\[([^=\]]+)(?:="([^"]*)")?\]$/);
    const visit = (node: MiniNode): void => {
      for (const child of node.childNodes) {
        if (child instanceof MiniElement) {
          if (attrMatch) {
            const attrName = attrMatch[1]!;
            const attrVal = attrMatch[2];
            if (
              child.hasAttribute(attrName) &&
              (attrVal === undefined || child.getAttribute(attrName) === attrVal)
            ) {
              out.push(child);
            }
          } else if (child.tagName === selector.toUpperCase()) {
            out.push(child);
          }
          visit(child);
        }
      }
    };
    visit(this);
    return out;
  }
  querySelector(selector: string): MiniElement | null {
    return this.querySelectorAll(selector)[0] ?? null;
  }
}

class MiniDocument extends MiniNode {
  documentElement: MiniElement;
  body: MiniElement;
  activeElement: MiniElement | null = null;
  defaultView: unknown = null;

  constructor() {
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    super(9, "#document", null as any);
    this.ownerDocument = this;
    this.documentElement = new MiniElement("html", this);
    this.body = new MiniElement("body", this);
    this.appendChild(this.documentElement);
    this.documentElement.appendChild(this.body);
  }
  createElement(tag: string): MiniElement {
    return new MiniElement(tag, this);
  }
  createElementNS(_ns: string, tag: string): MiniElement {
    return new MiniElement(tag, this);
  }
  createTextNode(text: string): MiniNode {
    const n = new MiniNode(3, "#text", this);
    n.nodeValue = String(text);
    return n;
  }
  createComment(text: string): MiniNode {
    const n = new MiniNode(8, "#comment", this);
    n.nodeValue = String(text);
    return n;
  }
}

function installMiniDom(opts?: { deferredRaf?: boolean }) {
  const doc = new MiniDocument();
  const storageMap = new Map<string, string>();
  const storage = {
    get length() {
      return storageMap.size;
    },
    getItem: (k: string) => storageMap.get(k) ?? null,
    setItem: (k: string, v: string) => {
      storageMap.set(k, String(v));
    },
    removeItem: (k: string) => {
      storageMap.delete(k);
    },
    clear: () => storageMap.clear(),
  };
  class MiniIFrameElement extends MiniElement {}
  class MiniShadowRoot extends MiniNode {}
  const winListeners = new Map<string, Set<MiniListener>>();
  let rafSeq = 0;
  const rafQueue = new Map<number, () => void>();
  const cancelledRafIds: number[] = [];
  const flushRaf = (): number => {
    const batch = Array.from(rafQueue.entries());
    rafQueue.clear();
    for (const [, cb] of batch) {
      cb();
    }
    return batch.length;
  };
  const win = {
    document: doc,
    innerHeight: 800,
    innerWidth: 1280,
    localStorage: storage,
    navigator: { clipboard: { writeText: async () => {} } },
    Node: MiniNode,
    Element: MiniElement,
    HTMLElement: MiniElement,
    HTMLTextAreaElement: MiniElement,
    HTMLInputElement: MiniElement,
    HTMLIFrameElement: MiniIFrameElement,
    ShadowRoot: MiniShadowRoot,
    Event: MiniEvent,
    addEventListener: (t: string, fn: MiniListener) => {
      let set = winListeners.get(t);
      if (!set) {
        set = new Set();
        winListeners.set(t, set);
      }
      set.add(fn);
    },
    removeEventListener: (t: string, fn: MiniListener) => {
      winListeners.get(t)?.delete(fn);
    },
    dispatchEvent: () => true,
    requestAnimationFrame: (cb: () => void) => {
      const id = ++rafSeq;
      if (opts?.deferredRaf) {
        rafQueue.set(id, cb);
      } else {
        cb();
      }
      return id;
    },
    cancelAnimationFrame: (id: number) => {
      if (rafQueue.delete(id)) {
        cancelledRafIds.push(id);
      }
    },
    matchMedia: () => ({
      matches: false,
      addEventListener: () => {},
      removeEventListener: () => {},
    }),
  };
  doc.defaultView = win;

  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.stubGlobal("window", win);
  vi.stubGlobal("document", doc);
  vi.stubGlobal("localStorage", storage);
  vi.stubGlobal("Node", MiniNode);
  vi.stubGlobal("Element", MiniElement);
  vi.stubGlobal("HTMLElement", MiniElement);
  vi.stubGlobal("HTMLTextAreaElement", MiniElement);
  vi.stubGlobal("HTMLInputElement", MiniElement);
  vi.stubGlobal("HTMLIFrameElement", class MiniIFrameElement extends MiniElement {});
  vi.stubGlobal("ShadowRoot", class MiniShadowRoot extends MiniNode {});
  vi.stubGlobal("Event", MiniEvent);
  vi.stubGlobal("requestAnimationFrame", win.requestAnimationFrame);
  vi.stubGlobal("cancelAnimationFrame", win.cancelAnimationFrame);

  const container = doc.createElement("div");
  doc.body.appendChild(container);
  return {
    doc,
    container,
    storage,
    flushRaf,
    pendingRafCount: () => rafQueue.size,
    cancelledRafIds,
  };
}

function makeProject(): Project {
  return {
    id: "p_1",
    name: "workbench",
    path: "/tmp/repo",
    is_git_repo: true,
    default_model: "qwen",
    created_at: "2026-12-13T00:00:00Z",
    archived_at: null,
    sort_key: 0,
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("Mounted behavioral tests — real Composer Ask ↗, monotonic nonces, thread switching, tiled routing", () => {
  it("appends two consecutive Ask ↗ clicks cleanly, isolates threads on switch, routes tiled Composers strictly by threadId, and calls onSend 0 times", async () => {
    const { doc, container } = installMiniDom();
    vi.spyOn(api, "listBranches").mockResolvedValue({
      branch: "feat/a",
      base_branch: "main",
      branches: ["main", "feat/a"],
    });
    vi.spyOn(api, "harnessModels").mockResolvedValue([]);

    // Seed existing drafts via real draftStorage for Thread A and Thread B.
    saveDraft("project:t_alpha", "Explain");
    saveDraft("project:t_beta", "Beta existing draft");

    const threadA = makeThread({ id: "t_alpha", title: "Alpha" });
    const threadB = makeThread({ id: "t_beta", title: "Beta" });
    const project = makeProject();
    const onSend = vi.fn().mockResolvedValue(true);

    let triggerAsk!: (threadId: string, ref: string) => void;
    let switchActive!: (tid: "t_alpha" | "t_beta") => void;
    let setTiled!: (tiled: boolean) => void;

    function TestHost() {
      const [activeId, setActiveId] = useState<"t_alpha" | "t_beta">("t_alpha");
      const [tiledMode, setTiledMode] = useState(false);
      // Use the EXACT production hook called by App.tsx so any regression in
      // production nonce allocation or consume/gating logic fails this test.
      const { enqueueInsert, consumeInsert, insertForThread } =
        useComposerInsertQueue();

      triggerAsk = enqueueInsert;
      switchActive = setActiveId;
      setTiled = setTiledMode;

      const makeComposerProps = (th: Thread) => ({
        thread: th,
        project,
        endpoints: [],
        harnesses: [],
        harnessLocked: false,
        running: false,
        queued: [],
        onEditQueue: async () => {},
        onCancelQueue: async () => {},
        onReorderQueue: async () => {},
        onPromoteQueue: async () => {},
        onSend,
        onPatch: () => {},
        onRefreshProbe: () => {},
        onConnect: async () => {},
        onError: () => {},
        onStop: () => {},
        insertRequest: insertForThread(th.id),
        onConsumeInsert: consumeInsert,
      });

      if (tiledMode) {
        return (
          <div>
            <div data-tile="t_alpha">
              <Composer key={threadA.id} {...makeComposerProps(threadA)} />
            </div>
            <div data-tile="t_beta">
              <Composer key={threadB.id} {...makeComposerProps(threadB)} />
            </div>
          </div>
        );
      }
      const active = activeId === "t_alpha" ? threadA : threadB;
      return <Composer key={active.id} {...makeComposerProps(active)} />;
    }

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(<TestHost />);
    });

    // Verify Thread A hydrated its existing draft.
    const textareaA = () => container.querySelector("textarea")!;
    expect(textareaA().value).toBe("Explain");

    // 1. First Ask ↗ on Thread A (nonce = 1) -> appends cleanly and consumes pending insert.
    await act(async () => {
      triggerAsk("t_alpha", formatAskReference("src/math.js", { start: 10, end: 14 }));
    });
    expect(textareaA().value).toBe("Explain @src/math.js:10-14 ");
    expect(doc.activeElement).toBe(textareaA());

    // 2. Second consecutive Ask ↗ on Thread A (monotonic nonce = 2!) -> ALSO appends cleanly!
    await act(async () => {
      triggerAsk("t_alpha", formatAskReference("src/math.test.js"));
    });
    expect(textareaA().value).toBe("Explain @src/math.js:10-14 @src/math.test.js ");

    // 3. Switch to Thread B -> Thread B's draft is completely untouched (no contamination!).
    await act(async () => {
      switchActive("t_beta");
    });
    expect(container.querySelector("textarea")!.value).toBe("Beta existing draft");

    // 4. Ask on Thread A while Thread B is active -> Thread B MUST NOT be contaminated!
    await act(async () => {
      triggerAsk("t_alpha", formatAskReference("src/only-alpha.ts"));
    });
    expect(container.querySelector("textarea")!.value).toBe("Beta existing draft");

    // 5. Switch to Tiled mode (both Thread A & Thread B Composers mounted simultaneously):
    // Pending Thread A insert lands ONLY in Tile A, leaving Tile B untouched.
    await act(async () => {
      setTiled(true);
    });
    const tileATextarea = container
      .querySelector('[data-tile="t_alpha"]')!
      .querySelector("textarea")!;
    const tileBTextarea = container
      .querySelector('[data-tile="t_beta"]')!
      .querySelector("textarea")!;
    expect(tileATextarea.value).toBe(
      "Explain @src/math.js:10-14 @src/math.test.js @src/only-alpha.ts ",
    );
    expect(tileBTextarea.value).toBe("Beta existing draft");

    // 6. Ask ↗ targeted at Tile B lands ONLY in Tile B (nonce = 4).
    await act(async () => {
      triggerAsk("t_beta", formatAskReference("src/beta.ts", { start: 3, end: 8 }));
    });
    expect(tileBTextarea.value).toBe("Beta existing draft @src/beta.ts:3-8 ");
    expect(tileATextarea.value).toBe(
      "Explain @src/math.js:10-14 @src/math.test.js @src/only-alpha.ts ",
    );

    // NEVER auto-sent!
    expect(onSend).not.toHaveBeenCalled();

    await act(async () => {
      root.unmount();
    });
  });
});

describe("Mounted behavioral tests — DiffViewer terminal context errors & synchronous diffGeneration invalidation", () => {
  it("disables context expand button on terminal source error while keeping error notice visible, and allows retry on transient error", async () => {
    expect(isTerminalContextError(new ApiError("not_found", "staged file not found in index", 404))).toBe(true);
    expect(isTerminalContextError(new ApiError("unsupported", "unsupported media type", 415))).toBe(true);
    expect(isTerminalContextError(new ApiError("invalid", "cannot expand context for binary file", 400))).toBe(true);
    expect(isTerminalContextError(new Error("missing blob"))).toBe(true);
    expect(isTerminalContextError(new Error("path does not exist in index"))).toBe(true);
    expect(isTerminalContextError(new ApiError("unavailable", "temporary backend outage", 503))).toBe(false);

    const { container } = installMiniDom();
    const files = parseStructuredDiffFiles(makeScopedDiff().files!);

    // First test transient 503 error -> button stays enabled for retry, then terminal 404 -> button disabled!
    let attempt = 0;
    const fetchContext = vi.fn(async () => {
      attempt += 1;
      if (attempt === 1) {
        throw new ApiError("internal", "temporary server hiccup", 503);
      }
      throw new ApiError("not_found", "staged file not found in index", 404);
    });

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(
        <DiffViewer
          threadId="t_1"
          files={files}
          viewMode="unified"
          scope="all"
          diffGeneration={1}
          fetchContext={fetchContext}
        />,
      );
    });

    const expandBtn = () => container.querySelector("[data-diff-expand-context]")!;
    expect(expandBtn().disabled).toBe(false);

    // Click 1: transient 503 -> error notice shown, button remains enabled for retry.
    await act(async () => {
      expandBtn().click();
    });
    expect(container.querySelector("[data-diff-context-error]")?.textContent).toContain(
      "temporary server hiccup",
    );
    expect(expandBtn().disabled).toBe(false);

    // Click 2: terminal 404 -> button becomes disabled while explanatory error notice stays visible!
    await act(async () => {
      expandBtn().click();
    });
    expect(expandBtn().disabled).toBe(true);
    expect(expandBtn().textContent).toBe("Context unavailable");
    expect(container.querySelector("[data-diff-context-error]")?.textContent).toContain(
      "staged file not found in index",
    );

    // Further clicks do not fire additional fetches.
    await act(async () => {
      expandBtn().click();
    });
    expect(fetchContext).toHaveBeenCalledTimes(2);

    await act(async () => {
      root.unmount();
    });
  });

  it("synchronously hides prior expanded context lines on the very first render pass when diffGeneration changes", async () => {
    const { container } = installMiniDom();
    const files = parseStructuredDiffFiles(makeScopedDiff().files!);

    const fetchContext = vi.fn(async () => ({
      file: "src/math.js",
      start: 1,
      end: 9,
      total_lines: 20,
      lines: [
        { line: 1, text: "OLD_GEN_EXPANDED_LINE_1" },
        { line: 2, text: "OLD_GEN_EXPANDED_LINE_2" },
      ],
    }));

    // Track whether the very first DOM commit after diffGeneration bumps (checked in
    // useLayoutEffect BEFORE passive useEffect!) EVER contains stale expanded lines!
    const layoutSawStaleOnGen2: boolean[] = [];

    function ProbeHost({ generation }: { generation: number }) {
      useLayoutEffect(() => {
        if (generation === 2) {
          layoutSawStaleOnGen2.push(
            container.querySelector("[data-diff-expanded-context]") !== null,
          );
        }
      }, [generation]);

      return (
        <DiffViewer
          threadId="t_1"
          files={files}
          viewMode="unified"
          scope="all"
          diffGeneration={generation}
          fetchContext={fetchContext}
        />
      );
    }

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(<ProbeHost generation={1} />);
    });

    // Expand context in generation 1.
    await act(async () => {
      container.querySelector("[data-diff-expand-context]")!.click();
    });
    expect(container.querySelector("[data-diff-expanded-context]")?.textContent).toContain(
      "OLD_GEN_EXPANDED_LINE_1",
    );

    // Re-render the SAME mounted DiffViewer instance with diffGeneration={2}.
    // Because activeExpandedGaps is gated synchronously during render, useLayoutEffect
    // (which runs BEFORE passive useEffect) already observes zero stale expanded lines!
    await act(async () => {
      root.render(<ProbeHost generation={2} />);
    });

    expect(layoutSawStaleOnGen2).toEqual([false]);
    expect(container.querySelector("[data-diff-expanded-context]")).toBeNull();

    await act(async () => {
      root.unmount();
    });
  });
});

describe("Wave 3.7 tactile bug fixes — Ask ↗ focus retention & receipt file chip scroll timing", () => {
  it("Bug 1: clicking a focusable hunk Ask ↗ button keeps focus on Composer textarea with caret at end (including after Split un-expand / late click-focus and thread-switch cleanup)", async () => {
    const { doc, container, flushRaf, pendingRafCount, cancelledRafIds } = installMiniDom({
      deferredRaf: true,
    });
    vi.spyOn(api, "listBranches").mockResolvedValue({
      branch: "feat/tactile",
      base_branch: "main",
      branches: ["main", "feat/tactile"],
    });
    vi.spyOn(api, "harnessModels").mockResolvedValue([]);

    saveDraft("project:t_focus_1", "Can you check ");
    saveDraft("project:t_focus_2", "Other thread draft");

    const thread1 = makeThread({ id: "t_focus_1", title: "Focus Thread 1" });
    const thread2 = makeThread({ id: "t_focus_2", title: "Focus Thread 2" });
    const project = makeProject();

    let switchThread!: (tid: "t_focus_1" | "t_focus_2") => void;

    function AskFocusHost() {
      const [activeId, setActiveId] = useState<"t_focus_1" | "t_focus_2">("t_focus_1");
      const [drawerExpanded, setDrawerExpanded] = useState(false);
      const { enqueueInsert, consumeInsert, insertForThread } = useComposerInsertQueue();
      switchThread = setActiveId;

      const active = activeId === "t_focus_1" ? thread1 : thread2;
      return (
        <div>
          <Composer
            key={active.id}
            thread={active}
            project={project}
            endpoints={[]}
            harnesses={[]}
            harnessLocked={false}
            running={false}
            queued={[]}
            onEditQueue={async () => {}}
            onCancelQueue={async () => {}}
            onReorderQueue={async () => {}}
            onPromoteQueue={async () => {}}
            onSend={async () => true}
            onPatch={() => {}}
            onRefreshProbe={() => {}}
            onConnect={async () => {}}
            onError={() => {}}
            onStop={() => {}}
            insertRequest={insertForThread(active.id)}
            onConsumeInsert={consumeInsert}
          />
          <button
            type="button"
            data-diff-ask-hunk
            onClick={() => {
              enqueueInsert(
                active.id,
                formatAskReference("math.test.js", { start: 9, end: 17 }),
              );
              setDrawerExpanded(false);
            }}
          >
            Ask ↗
          </button>
          <button
            type="button"
            data-simulate-split
            onClick={() => setDrawerExpanded(true)}
          >
            {drawerExpanded ? "expanded" : "side"}
          </button>
        </div>
      );
    }

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(<AskFocusHost />);
    });

    const getTextarea = () => container.querySelector("textarea")!;
    const getAskBtn = () => container.querySelector("[data-diff-ask-hunk]")!;

    expect(getTextarea().value).toBe("Can you check ");

    // Simulate a real clickable Ask ↗ button that takes focus on click!
    await act(async () => {
      const btn = getAskBtn();
      btn.focus();
      expect(doc.activeElement).toBe(btn);
      btn.click();
    });

    // Even before RAF flushes, immediate focus already moved activeElement to textarea
    // and placed the caret right after `@math.test.js:9-17 `.
    expect(getTextarea().value).toBe("Can you check @math.test.js:9-17 ");
    expect(doc.activeElement).toBe(getTextarea());
    expect(getTextarea().selectionStart).toBe(getTextarea().value.length);
    expect(getTextarea().selectionEnd).toBe(getTextarea().value.length);

    // Flush the verification RAF and confirm focus & caret remain cleanly on textarea.
    await act(async () => {
      flushRaf();
    });
    expect(doc.activeElement).toBe(getTextarea());
    expect(getTextarea().selectionStart).toBe(getTextarea().value.length);

    // Simulate auto-expanded Split / late click-focus stealing focus back onto the
    // Ask ↗ button on the same tick before RAF settles: RAF MUST restore focus & caret!
    await act(async () => {
      const btn = getAskBtn();
      btn.focus();
      btn.click();
      // Browser click-focus lands on the button after the immediate commit tick.
      btn.focus();
      expect(doc.activeElement).toBe(btn);
    });
    expect(pendingRafCount()).toBeGreaterThan(0);

    await act(async () => {
      flushRaf();
    });
    expect(getTextarea().value).toBe(
      "Can you check @math.test.js:9-17 @math.test.js:9-17 ",
    );
    expect(doc.activeElement).toBe(getTextarea());
    expect(getTextarea().selectionStart).toBe(getTextarea().value.length);

    // Switching threads while a focus RAF is still pending cancels the old RAF
    // cleanly so it cannot steal focus back to the previous thread's unmounted textarea.
    const prevCancelledCount = cancelledRafIds.length;
    const oldTextarea = getTextarea();
    await act(async () => {
      const btn = getAskBtn();
      btn.focus();
      btn.click();
    });
    expect(pendingRafCount()).toBeGreaterThan(0);

    await act(async () => {
      switchThread("t_focus_2");
    });
    expect(cancelledRafIds.length).toBeGreaterThan(prevCancelledCount);
    expect(oldTextarea.isConnected).toBe(false);

    await act(async () => {
      flushRaf();
    });
    expect(doc.activeElement).toBe(getTextarea());
    expect(getTextarea().value).toBe("Other thread draft");

    await act(async () => {
      root.unmount();
    });
  });

  it("Bug 3: waits for cross-scope All changes load before scrolling receipt file chip, cancels stale RAF on rapid switching, and re-scrolls on monotonic nonce", async () => {
    clearDiffCacheForTest();
    const { container, flushRaf, pendingRafCount, cancelledRafIds } = installMiniDom({
      deferredRaf: true,
    });

    const scrolledPaths: string[] = [];
    vi.spyOn(MiniElement.prototype, "scrollIntoView").mockImplementation(function (
      this: MiniElement,
    ) {
      const filePath = this.getAttribute("data-diff-file");
      if (filePath) scrolledPaths.push(filePath);
    });

    const thread = makeThread({ id: "t_scroll_timing" });
    const uncommittedEmptyDiff: Diff = {
      thread_id: thread.id,
      branch: thread.branch,
      base_branch: "main",
      base_ref: "main",
      staged: "",
      unstaged: "",
      untracked: "",
      ahead_commits: 1,
      ahead: 1,
      behind: 0,
      scope: "uncommitted",
      all_count: 2,
      uncommitted_count: 0,
      files: [],
    };
    const allTwoFilesDiff: Diff = {
      thread_id: thread.id,
      branch: thread.branch,
      base_branch: "main",
      base_ref: "main",
      staged: "",
      unstaged: "",
      untracked: "",
      ahead_commits: 1,
      ahead: 1,
      behind: 0,
      scope: "all",
      all_count: 2,
      uncommitted_count: 0,
      files: [
        {
          path: "math.js",
          status: "M",
          additions: 1,
          deletions: 1,
          binary: false,
          truncated: false,
          diff: "diff --git a/math.js b/math.js\n--- a/math.js\n+++ b/math.js\n@@ -1,2 +1,2 @@\n-export const add = (a, b) => a - b;\n+export const add = (a, b) => a + b;\n",
        },
        {
          path: "math.test.js",
          status: "M",
          additions: 2,
          deletions: 0,
          binary: false,
          truncated: false,
          diff: "diff --git a/math.test.js b/math.test.js\n--- a/math.test.js\n+++ b/math.test.js\n@@ -9,3 +9,5 @@\n test('add', () => {\n+  expect(add(1, 2)).toBe(3);\n+  expect(add(0, 0)).toBe(0);\n });\n",
        },
      ],
    };

    let resolveAllDiff!: (d: Diff) => void;
    const requestedScopes: string[] = [];
    const fetchDiff = vi.fn(
      (_id: string, opts?: { signal?: AbortSignal; scope?: "all" | "uncommitted" }) => {
        const s = opts?.scope ?? "all";
        requestedScopes.push(s);
        if (s === "uncommitted") {
          return Promise.resolve(uncommittedEmptyDiff);
        }
        return new Promise<Diff>((resolve) => {
          resolveAllDiff = resolve;
        });
      },
    );

    let setNav!: (req: DiffNavigationRequest | null) => void;
    function ScrollTimingHost() {
      const [navRequest, setNavRequest] = useState<DiffNavigationRequest | null>(null);
      setNav = setNavRequest;
      return (
        <GitPanel
          thread={thread}
          liveNonce="live:scroll"
          initialScope="uncommitted"
          navRequest={navRequest}
          fetchDiff={fetchDiff}
          onError={() => {}}
        />
      );
    }

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(<ScrollTimingHost />);
    });

    // 1. Drawer is on Uncommitted with 0 files.
    expect(requestedScopes).toEqual(["uncommitted"]);
    expect(container.querySelector('[data-diff-file="math.test.js"]')).toBeNull();

    // 2. User clicks receipt chip `math.test.js` -> GitPanel escalates to `all`,
    //    which is still loading asynchronously. scrollIntoView MUST NOT fire yet!
    await act(async () => {
      setNav({ file: "math.test.js", nonce: 1 });
    });
    expect(requestedScopes).toEqual(["uncommitted", "all"]);
    expect(scrolledPaths).toEqual([]);
    await act(async () => {
      flushRaf();
    });
    expect(scrolledPaths).toEqual([]);

    // 3. Async `All changes` resolves with math.js & math.test.js.
    await act(async () => {
      resolveAllDiff(allTwoFilesDiff);
    });
    // Card is mounted and highlighted, waiting for the scheduled RAF to scroll.
    const mathTestCard = container.querySelector('[data-diff-file="math.test.js"]')!;
    expect(mathTestCard).not.toBeNull();
    expect(mathTestCard.getAttribute("data-diff-file-active")).toBe("true");
    expect(mathTestCard.getAttribute("data-diff-file-collapsed")).toBe("false");
    expect(pendingRafCount()).toBe(1);
    expect(scrolledPaths).toEqual([]);

    // Flush RAF -> scrollIntoView now runs on the newly mounted `math.test.js` card!
    await act(async () => {
      flushRaf();
    });
    expect(scrolledPaths).toEqual(["math.test.js"]);

    // 4. Rapidly alternate `math.js` (nonce 2) -> `math.test.js` (nonce 3) before RAF fires:
    //    stale RAF for `math.js` must be canceled so only `math.test.js` scrolls!
    const cancelledBefore = cancelledRafIds.length;
    await act(async () => {
      setNav({ file: "math.js", nonce: 2 });
    });
    expect(pendingRafCount()).toBe(1);
    await act(async () => {
      setNav({ file: "math.test.js", nonce: 3 });
    });
    expect(cancelledRafIds.length).toBe(cancelledBefore + 1);

    await act(async () => {
      flushRaf();
    });
    expect(scrolledPaths).toEqual(["math.test.js", "math.test.js"]);

    // 5. Switch to `math.js` (nonce 4), then click `math.js` again (nonce 5):
    //    monotonic nonce re-scrolls even when targeting the same file twice!
    await act(async () => {
      setNav({ file: "math.js", nonce: 4 });
    });
    await act(async () => {
      flushRaf();
    });
    await act(async () => {
      setNav({ file: "math.js", nonce: 5 });
    });
    await act(async () => {
      flushRaf();
    });
    expect(scrolledPaths).toEqual([
      "math.test.js",
      "math.test.js",
      "math.js",
      "math.js",
    ]);

    await act(async () => {
      root.unmount();
    });
    clearDiffCacheForTest();
  });

  it("Bug 3: expands an auto-collapsed file card before committing the scrollIntoView frame", async () => {
    const { container, flushRaf } = installMiniDom({ deferredRaf: true });
    const scrolledDuringCollapsed: boolean[] = [];
    vi.spyOn(MiniElement.prototype, "scrollIntoView").mockImplementation(function (
      this: MiniElement,
    ) {
      scrolledDuringCollapsed.push(this.getAttribute("data-diff-file-collapsed") === "true");
    });

    const manyLines = Array.from(
      { length: LARGE_FILE_DIFF_LINE_THRESHOLD + 10 },
      (_, i) => `+line ${i + 1}`,
    ).join("\n");
    const files = parseUnifiedDiff(
      [
        "diff --git a/big.js b/big.js",
        "new file mode 100644",
        "--- /dev/null",
        "+++ b/big.js",
        `@@ -0,0 +1,${LARGE_FILE_DIFF_LINE_THRESHOLD + 10} @@`,
        manyLines,
      ].join("\n"),
    );

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(
        <DiffViewer
          threadId="t_big"
          files={files}
          viewMode="unified"
          scope="all"
          loadedScope="all"
          loading={false}
          navRequest={{ file: "big.js", nonce: 1 }}
        />,
      );
    });

    await act(async () => {
      flushRaf();
    });

    const bigCard = container.querySelector('[data-diff-file="big.js"]')!;
    expect(bigCard.getAttribute("data-diff-file-collapsed")).toBe("false");
    expect(scrolledDuringCollapsed).toEqual([false]);

    await act(async () => {
      root.unmount();
    });
  });

  it("P2 #03: uses instant scrollIntoView(behavior='auto') and explicitly updates .wt-body scrollTop across scope switches and alternating chips", async () => {
    clearDiffCacheForTest();
    const { container, flushRaf } = installMiniDom({ deferredRaf: true });

    const scrollCalls: Array<{ path: string; opts?: ScrollIntoViewOptions }> = [];
    vi.spyOn(MiniElement.prototype, "scrollIntoView").mockImplementation(function (
      this: MiniElement,
      opts?: ScrollIntoViewOptions,
    ) {
      const filePath = this.getAttribute("data-diff-file");
      if (filePath) scrollCalls.push({ path: filePath, opts });
    });

    const thread = makeThread({ id: "t_explicit_scroll" });
    const uncommittedEmptyDiff: Diff = {
      thread_id: thread.id,
      branch: thread.branch,
      base_branch: "main",
      base_ref: "main",
      staged: "",
      unstaged: "",
      untracked: "",
      ahead_commits: 1,
      ahead: 1,
      behind: 0,
      scope: "uncommitted",
      all_count: 2,
      uncommitted_count: 0,
      files: [],
    };
    const allTwoFilesDiff: Diff = {
      thread_id: thread.id,
      branch: thread.branch,
      base_branch: "main",
      base_ref: "main",
      staged: "",
      unstaged: "",
      untracked: "",
      ahead_commits: 1,
      ahead: 1,
      behind: 0,
      scope: "all",
      all_count: 2,
      uncommitted_count: 0,
      files: [
        {
          path: "math.js",
          status: "M",
          additions: 1,
          deletions: 1,
          binary: false,
          truncated: false,
          diff: "diff --git a/math.js b/math.js\n--- a/math.js\n+++ b/math.js\n@@ -1,2 +1,2 @@\n-export const add = (a, b) => a - b;\n+export const add = (a, b) => a + b;\n",
        },
        {
          path: "math.test.js",
          status: "M",
          additions: 2,
          deletions: 0,
          binary: false,
          truncated: false,
          diff: "diff --git a/math.test.js b/math.test.js\n--- a/math.test.js\n+++ b/math.test.js\n@@ -9,3 +9,5 @@\n test('add', () => {\n+  expect(add(1, 2)).toBe(3);\n+  expect(add(0, 0)).toBe(0);\n });\n",
        },
      ],
    };

    const fetchDiff = vi.fn(
      (_id: string, opts?: { signal?: AbortSignal; scope?: "all" | "uncommitted" }) =>
        Promise.resolve(
          (opts?.scope ?? "all") === "uncommitted"
            ? uncommittedEmptyDiff
            : allTwoFilesDiff,
        ),
    );

    let setNav!: (req: DiffNavigationRequest | null) => void;
    function ScrollContainerHost() {
      const [navRequest, setNavRequest] = useState<DiffNavigationRequest | null>(null);
      setNav = setNavRequest;
      return (
        <GitPanel
          thread={thread}
          liveNonce="live:explicit-scroll"
          initialScope="uncommitted"
          navRequest={navRequest}
          fetchDiff={fetchDiff}
          onError={() => {}}
        />
      );
    }

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(<ScrollContainerHost />);
    });

    // Simulate realistic scroll container geometry: viewport height 400px,
    // scrollHeight 900px, math.js at offset 0..490, math.test.js at 501px
    // (101px below the 400px viewport fold!).
    const bodyEl = container.querySelector("[data-diff-card]")!;
    expect(bodyEl).not.toBeNull();
    bodyEl.clientHeight = 400;
    bodyEl.scrollHeight = 900;
    bodyEl.scrollTop = 0;
    bodyEl.rectOverride = () => ({
      top: 100,
      bottom: 500,
      left: 0,
      right: 520,
      width: 520,
      height: 400,
    });

    // Click receipt chip for math.test.js while on Uncommitted -> switches to All changes.
    await act(async () => {
      setNav({ file: "math.test.js", nonce: 1 });
    });

    const mathCard = container.querySelector('[data-diff-file="math.js"]')!;
    const mathTestCard = container.querySelector('[data-diff-file="math.test.js"]')!;
    expect(mathCard).not.toBeNull();
    expect(mathTestCard).not.toBeNull();
    mathCard.rectOverride = () => ({
      top: 100 - bodyEl.scrollTop,
      bottom: 590 - bodyEl.scrollTop,
      left: 0,
      right: 500,
      width: 500,
      height: 490,
    });
    mathTestCard.rectOverride = () => ({
      top: 100 + 501 - bodyEl.scrollTop,
      bottom: 100 + 681 - bodyEl.scrollTop,
      left: 0,
      right: 500,
      width: 500,
      height: 180,
    });

    await act(async () => {
      flushRaf();
    });

    // scrollIntoView ran with behavior: "auto" (never "smooth") AND .wt-body.scrollTop
    // was explicitly scrolled to maxScroll (500px), bringing math.test.js into view!
    expect(scrollCalls).toHaveLength(1);
    expect(scrollCalls[0]!.path).toBe("math.test.js");
    expect(scrollCalls[0]!.opts?.behavior).toBe("auto");
    expect(scrollCalls[0]!.opts?.block).toBe("start");
    expect(bodyEl.scrollTop).toBe(500);
    expect(mathTestCard.getBoundingClientRect().top).toBe(101);

    // Alternate back to math.js receipt chip -> scrollTop returns to 0!
    await act(async () => {
      setNav({ file: "math.js", nonce: 2 });
    });
    await act(async () => {
      flushRaf();
    });
    expect(scrollCalls).toHaveLength(2);
    expect(scrollCalls[1]!.path).toBe("math.js");
    expect(bodyEl.scrollTop).toBe(0);
    expect(mathCard.getBoundingClientRect().top).toBe(100);

    await act(async () => {
      root.unmount();
    });
    clearDiffCacheForTest();
  });

  it("P2 #04: shows clear committed-file notice with 1-click View in All changes when switching to Uncommitted after focusing a committed receipt file", async () => {
    clearDiffCacheForTest();
    const { container, flushRaf } = installMiniDom({ deferredRaf: true });

    const scrolledPaths: string[] = [];
    vi.spyOn(MiniElement.prototype, "scrollIntoView").mockImplementation(function (
      this: MiniElement,
    ) {
      const filePath = this.getAttribute("data-diff-file");
      if (filePath) scrolledPaths.push(filePath);
    });

    const thread = makeThread({ id: "t_committed_banner" });
    const uncommittedCleanDiff: Diff = {
      thread_id: thread.id,
      branch: thread.branch,
      base_branch: "main",
      base_ref: "main",
      worktree_head: "head-committed",
      staged: "",
      unstaged: "",
      untracked: "",
      ahead_commits: 1,
      ahead: 1,
      behind: 0,
      scope: "uncommitted",
      all_count: 2,
      uncommitted_count: 0,
      files: [],
    };
    const allCommittedDiff: Diff = {
      thread_id: thread.id,
      branch: thread.branch,
      base_branch: "main",
      base_ref: "main",
      worktree_head: "head-committed",
      staged: "",
      unstaged: "",
      untracked: "",
      ahead_commits: 1,
      ahead: 1,
      behind: 0,
      scope: "all",
      all_count: 2,
      uncommitted_count: 0,
      files: [
        {
          path: "math.js",
          status: "M",
          additions: 1,
          deletions: 1,
          binary: false,
          truncated: false,
          diff: "diff --git a/math.js b/math.js\n--- a/math.js\n+++ b/math.js\n@@ -1,2 +1,2 @@\n-export const add = (a, b) => a - b;\n+export const add = (a, b) => a + b;\n",
        },
        {
          path: "math.test.js",
          status: "M",
          additions: 2,
          deletions: 0,
          binary: false,
          truncated: false,
          diff: "diff --git a/math.test.js b/math.test.js\n--- a/math.test.js\n+++ b/math.test.js\n@@ -9,3 +9,5 @@\n test('add', () => {\n+  expect(add(1, 2)).toBe(3);\n+  expect(add(0, 0)).toBe(0);\n });\n",
        },
      ],
    };

    const fetchDiff = vi.fn(
      (_id: string, opts?: { signal?: AbortSignal; scope?: "all" | "uncommitted" }) =>
        Promise.resolve(
          (opts?.scope ?? "all") === "uncommitted"
            ? uncommittedCleanDiff
            : allCommittedDiff,
        ),
    );

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(
        <GitPanel
          thread={thread}
          liveNonce="live:committed"
          initialScope="all"
          navRequest={{ file: "math.test.js", nonce: 1 }}
          fetchDiff={fetchDiff}
          onError={() => {}}
        />,
      );
    });
    await act(async () => {
      flushRaf();
    });
    expect(scrolledPaths).toEqual(["math.test.js"]);
    expect(container.querySelector("[data-diff-file-missing]")).toBeNull();

    // User manually clicks the Uncommitted tab: drawer stays on Uncommitted and shows
    // the accurate committed-file message instead of "is no longer in this worktree diff".
    const uncommittedTab = container.querySelector('[data-diff-scope="uncommitted"]')!;
    expect(uncommittedTab).not.toBeNull();
    await act(async () => {
      uncommittedTab.click();
    });

    expect(uncommittedTab.getAttribute("aria-selected")).toBe("true");
    const banner = container.querySelector('[data-diff-file-missing="committed"]');
    expect(banner).not.toBeNull();
    expect(banner!.textContent).toContain("math.test.js");
    expect(banner!.textContent).toContain(
      "has no uncommitted changes (committed on this worktree).",
    );
    expect(banner!.textContent).not.toContain("is no longer in this worktree diff");

    // 1-click "View in All changes" returns to All changes, clears the banner, and re-scrolls!
    const viewAllBtn = container.querySelector("[data-diff-view-all-changes]")!;
    expect(viewAllBtn).not.toBeNull();
    expect(viewAllBtn.textContent).toBe("View in All changes");
    await act(async () => {
      viewAllBtn.click();
    });
    await act(async () => {
      flushRaf();
    });

    const allTab = container.querySelector('[data-diff-scope="all"]')!;
    expect(allTab.getAttribute("aria-selected")).toBe("true");
    expect(container.querySelector("[data-diff-file-missing]")).toBeNull();
    expect(
      container.querySelector('[data-diff-file="math.test.js"]')?.getAttribute("data-diff-file-active"),
    ).toBe("true");
    expect(scrolledPaths).toEqual(["math.test.js", "math.test.js"]);

    await act(async () => {
      root.unmount();
    });
    clearDiffCacheForTest();
  });

  it("P2 #04: still shows 'is no longer in this worktree diff' when a receipt file is genuinely absent from All changes", async () => {
    clearDiffCacheForTest();
    const { container } = installMiniDom({ deferredRaf: true });

    const thread = makeThread({ id: "t_removed_banner" });
    const allEmptyDiff: Diff = {
      thread_id: thread.id,
      branch: thread.branch,
      base_branch: "main",
      base_ref: "main",
      staged: "",
      unstaged: "",
      untracked: "",
      ahead_commits: 0,
      ahead: 0,
      behind: 0,
      scope: "all",
      all_count: 0,
      uncommitted_count: 0,
      files: [],
    };

    const fetchDiff = vi.fn(() => Promise.resolve(allEmptyDiff));

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(
        <GitPanel
          thread={thread}
          liveNonce="live:removed"
          initialScope="all"
          navRequest={{ file: "reverted.js", nonce: 1 }}
          fetchDiff={fetchDiff}
          onError={() => {}}
        />,
      );
    });

    const banner = container.querySelector('[data-diff-file-missing="removed"]');
    expect(banner).not.toBeNull();
    expect(banner!.textContent).toContain("reverted.js");
    expect(banner!.textContent).toContain("is no longer in this worktree diff.");
    expect(container.querySelector("[data-diff-view-all-changes]")).toBeNull();

    await act(async () => {
      root.unmount();
    });
    clearDiffCacheForTest();
  });

  it("P2 #04: reverted target file does NOT claim committed on Uncommitted even when another file is committed (ahead > 0, all_count > 0)", async () => {
    clearDiffCacheForTest();
    const { container } = installMiniDom({ deferredRaf: true });

    const thread = makeThread({ id: "t_reverted_with_other_committed" });
    const allWithOtherFileOnly: Diff = {
      thread_id: thread.id,
      branch: thread.branch,
      base_branch: "main",
      base_ref: "main",
      worktree_head: "head-other-1",
      staged: "",
      unstaged: "",
      untracked: "",
      ahead_commits: 1,
      ahead: 1,
      behind: 0,
      scope: "all",
      all_count: 1,
      uncommitted_count: 0,
      files: [
        {
          path: "math.js",
          status: "M",
          additions: 1,
          deletions: 1,
          binary: false,
          truncated: false,
          diff: "diff --git a/math.js b/math.js\n--- a/math.js\n+++ b/math.js\n@@ -1,2 +1,2 @@\n-export const add = (a, b) => a - b;\n+export const add = (a, b) => a + b;\n",
        },
      ],
    };
    const uncommittedEmptyDiff: Diff = {
      ...allWithOtherFileOnly,
      scope: "uncommitted",
      files: [],
    };

    const fetchDiff = vi.fn(
      (_id: string, opts?: { signal?: AbortSignal; scope?: "all" | "uncommitted" }) =>
        Promise.resolve(
          (opts?.scope ?? "all") === "uncommitted"
            ? uncommittedEmptyDiff
            : allWithOtherFileOnly,
        ),
    );

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(
        <GitPanel
          thread={thread}
          liveNonce="live:reverted-other"
          initialScope="all"
          navRequest={{ file: "math.test.js", nonce: 1 }}
          fetchDiff={fetchDiff}
          onError={() => {}}
        />,
      );
    });

    // On All changes: math.test.js is absent even though math.js is present (all_count=1, ahead=1).
    const allBanner = container.querySelector('[data-diff-file-missing="removed"]');
    expect(allBanner).not.toBeNull();
    expect(allBanner!.textContent).toContain("math.test.js");
    expect(allBanner!.textContent).toContain("is no longer in this worktree diff.");
    expect(container.querySelector("[data-diff-view-all-changes]")).toBeNull();

    // Switch to Uncommitted: MUST still say "is no longer in this worktree diff."
    // and MUST NOT infer math.test.js was committed from ahead=1 / all_count=1!
    const uncommittedTab = container.querySelector('[data-diff-scope="uncommitted"]')!;
    await act(async () => {
      uncommittedTab.click();
    });

    const uncommittedBanner = container.querySelector('[data-diff-file-missing="removed"]');
    expect(uncommittedBanner).not.toBeNull();
    expect(uncommittedBanner!.textContent).toContain("math.test.js");
    expect(uncommittedBanner!.textContent).toContain("is no longer in this worktree diff.");
    expect(uncommittedBanner!.textContent).not.toContain("committed on this worktree");
    expect(container.querySelector("[data-diff-view-all-changes]")).toBeNull();

    await act(async () => {
      root.unmount();
    });
    clearDiffCacheForTest();
  });

  it("P2 #04: viewing Uncommitted before All changes is fetched shows neutral notice + Check All changes without claiming committed", async () => {
    clearDiffCacheForTest();
    const { container, flushRaf } = installMiniDom({ deferredRaf: true });

    const scrolledPaths: string[] = [];
    vi.spyOn(MiniElement.prototype, "scrollIntoView").mockImplementation(function (
      this: MiniElement,
    ) {
      const filePath = this.getAttribute("data-diff-file");
      if (filePath) scrolledPaths.push(filePath);
    });

    const thread = makeThread({ id: "t_unfetched_all" });
    const uncommittedDiff: Diff = {
      thread_id: thread.id,
      branch: thread.branch,
      base_branch: "main",
      base_ref: "main",
      worktree_head: "head-v1",
      staged: "",
      unstaged: "",
      untracked: "",
      ahead_commits: 1,
      ahead: 1,
      behind: 0,
      scope: "uncommitted",
      all_count: 2,
      uncommitted_count: 0,
      files: [],
    };
    const allDiffV1: Diff = {
      ...uncommittedDiff,
      scope: "all",
      files: [
        {
          path: "math.js",
          status: "M",
          additions: 1,
          deletions: 1,
          binary: false,
          truncated: false,
          diff: "diff --git a/math.js b/math.js\n--- a/math.js\n+++ b/math.js\n@@ -1,2 +1,2 @@\n-export const add = (a, b) => a - b;\n+export const add = (a, b) => a + b;\n",
        },
        {
          path: "math.test.js",
          status: "M",
          additions: 2,
          deletions: 0,
          binary: false,
          truncated: false,
          diff: "diff --git a/math.test.js b/math.test.js\n--- a/math.test.js\n+++ b/math.test.js\n@@ -9,3 +9,5 @@\n test('add', () => {\n+  expect(add(1, 2)).toBe(3);\n+  expect(add(0, 0)).toBe(0);\n });\n",
        },
      ],
    };

    let holdAll = true;
    const fetchDiff = vi.fn(
      (_id: string, opts?: { signal?: AbortSignal; scope?: "all" | "uncommitted" }) => {
        if ((opts?.scope ?? "all") === "uncommitted") {
          return Promise.resolve(uncommittedDiff);
        }
        if (holdAll) {
          // Stay pending while user switches back to Uncommitted
          return new Promise<Diff>(() => {});
        }
        return Promise.resolve(allDiffV1);
      },
    );

    let setNav!: (req: DiffNavigationRequest | null) => void;
    let setNonce!: (nonce: string) => void;
    function UnfetchedAllHost() {
      const [navRequest, setNavRequest] = useState<DiffNavigationRequest | null>(null);
      const [liveNonce, setLiveNonce] = useState("live:epoch-1");
      setNav = setNavRequest;
      setNonce = setLiveNonce;
      return (
        <GitPanel
          thread={thread}
          liveNonce={liveNonce}
          initialScope="uncommitted"
          navRequest={navRequest}
          fetchDiff={fetchDiff}
          onError={() => {}}
        />
      );
    }

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(<UnfetchedAllHost />);
    });

    // Receipt click triggers auto-escalation to All changes, which is still pending.
    await act(async () => {
      setNav({ file: "math.test.js", nonce: 1 });
    });

    // User switches back to Uncommitted before All changes ever resolves.
    const uncommittedTab = container.querySelector('[data-diff-scope="uncommitted"]')!;
    await act(async () => {
      uncommittedTab.click();
    });

    // Must show neutral notice + "Check All changes", NOT "committed on this worktree"!
    const neutralBanner = container.querySelector('[data-diff-file-missing="uncommitted"]');
    expect(neutralBanner).not.toBeNull();
    expect(neutralBanner!.textContent).toContain("math.test.js");
    expect(neutralBanner!.textContent).toContain("has no uncommitted changes.");
    expect(neutralBanner!.textContent).not.toContain("committed on this worktree");
    const checkAllBtn = container.querySelector("[data-diff-view-all-changes]")!;
    expect(checkAllBtn).not.toBeNull();
    expect(checkAllBtn.textContent).toBe("Check All changes");

    // Clicking "Check All changes" fetches All changes and focuses math.test.js.
    holdAll = false;
    await act(async () => {
      checkAllBtn.click();
    });
    await act(async () => {
      flushRaf();
    });
    expect(container.querySelector("[data-diff-file-missing]")).toBeNull();
    expect(scrolledPaths).toEqual(["math.test.js"]);

    // Switching back to Uncommitted now knows math.test.js is committed in epoch-1.
    await act(async () => {
      uncommittedTab.click();
    });
    expect(container.querySelector('[data-diff-file-missing="committed"]')).not.toBeNull();

    // When liveNonce advances (new diff epoch) while staying on Uncommitted,
    // prior epoch's All changes cache must NOT be trusted -> reverts to neutral notice!
    await act(async () => {
      setNonce("live:epoch-2");
    });
    const epoch2Banner = container.querySelector('[data-diff-file-missing="uncommitted"]');
    expect(epoch2Banner).not.toBeNull();
    expect(epoch2Banner!.textContent).toContain("has no uncommitted changes.");
    expect(epoch2Banner!.textContent).not.toContain("committed on this worktree");
    expect(container.querySelector("[data-diff-view-all-changes]")?.textContent).toBe(
      "Check All changes",
    );

    await act(async () => {
      root.unmount();
    });
    clearDiffCacheForTest();
  });
});
