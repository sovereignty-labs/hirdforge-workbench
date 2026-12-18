/// <reference types="vite/client" />
// Vitest unit tests for the Multi-Stream Autotile Grid UI (Wave 1, Lane 2).
//
// The repo runs Vitest in pure Node (no jsdom, no node:fs), so markup
// assertions use react-dom/server's renderToStaticMarkup and the CSS
// regression check loads autotileGrid.css through Vite's `?raw` suffix
// (matching TomteSkillsPanel.test.tsx and draftStorage.test.ts).

import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import {
  AUTOTILE_DRAG_MIME,
  AUTOTILE_SHORTCUTS,
  AutotileGrid,
  autotileShortcutMatch,
  guardDecideHeld,
  matchAutotileShortcut,
  type AutotileGridClass,
  type AutotilePaneData,
} from "./AutotileGrid";
import GRID_CSS from "./autotileGrid.css?raw";
import type { MessagesResponse, Thread } from "./api";
import { liveStore } from "./liveStore";

function makeThread(id: string, title: string): Thread {
  return {
    id,
    project_id: "p_test",
    title,
    branch: `wb/${id}`,
    base_branch: "main",
    worktree_path: `/tmp/${id}`,
    session: null,
    created_at: "2026-12-06T00:00:00Z",
  };
}

function makePane(id: string, msgs: MessagesResponse | null = null): AutotilePaneData {
  return {
    thread: makeThread(id, `Thread ${id}`),
    projectName: "test-project",
    msgs,
    pendingQuestionsCount: 0,
    pendingSecretsCount: 0,
  };
}

function noop() {}
async function noopAsync(): Promise<boolean> {
  return true;
}

function renderGrid(
  panes: AutotilePaneData[],
  overrides: Partial<Parameters<typeof AutotileGrid>[0]> = {},
): string {
  return renderToStaticMarkup(
    <AutotileGrid
      panes={panes}
      focusedId={null}
      zoomedId={null}
      gridClass={"cols-2" as AutotileGridClass}
      autoFocus={false}
      onFocus={noop}
      onRemove={noop}
      onToggleZoom={noop}
      onToggleAutoFocus={noop}
      onExitGrid={noop}
      onDropThread={noop}
      onDecideHeld={noopAsync}
      onStopSession={noop}
      composer={<div data-test-composer>composer</div>}
      {...overrides}
    />,
  );
}

function panesOf(n: number): AutotilePaneData[] {
  return Array.from({ length: n }, (_, i) => makePane(`t_${i + 1}`));
}

describe("AutotileGrid markup", () => {
  it("exports the drag payload MIME constant", () => {
    expect(AUTOTILE_DRAG_MIME).toBe("application/x-workbench-thread");
  });

  it("renders a 2-pane grid with the cols-2 class and slot badges 1..2", () => {
    const html = renderGrid(panesOf(2), { gridClass: "cols-2" });
    expect(html).toContain('data-autotile-grid="cols-2"');
    expect(html).toContain("autotile-grid cols-2");
    expect(html).toContain('data-autotile-slot="1"');
    expect(html).toContain('data-autotile-slot="2"');
    expect(html).not.toContain('data-autotile-slot="3"');
  });

  it("renders a 4-pane grid with the cols-4 class and slot badges 1..4", () => {
    const html = renderGrid(panesOf(4), { gridClass: "cols-4" });
    expect(html).toContain('data-autotile-grid="cols-4"');
    for (const n of [1, 2, 3, 4]) {
      expect(html).toContain(`data-autotile-slot="${n}"`);
    }
    expect((html.match(/data-autotile-pane="t_/g) ?? []).length).toBe(4);
  });

  it("renders a 6-pane grid with the cols-6 class and slot badges 1..6", () => {
    const html = renderGrid(panesOf(6), { gridClass: "cols-6" });
    expect(html).toContain('data-autotile-grid="cols-6"');
    expect(html).toContain('data-autotile-slot="6"');
  });

  it("renders an 8-pane grid with the cols-8 class and slot badges 1..8", () => {
    const html = renderGrid(panesOf(8), { gridClass: "cols-8" });
    expect(html).toContain('data-autotile-grid="cols-8"');
    expect(html).toContain('data-autotile-slot="8"');
    expect(html).not.toContain('data-autotile-slot="9"');
  });

  it("marks the focused pane with data-autotile-focused=true", () => {
    const html = renderGrid(panesOf(4), {
      gridClass: "cols-4",
      focusedId: "t_2",
    });
    expect(html).toContain(
      'data-autotile-pane="t_2" data-autotile-focused="true"',
    );
    expect(html).toContain('data-autotile-pane="t_1" data-autotile-focused="false"');
    expect(html).toContain("autotile-pane is-focused");
  });

  it("zoom mode renders only the zoomed pane but keeps its original slot number", () => {
    const html = renderGrid(panesOf(4), {
      gridClass: "cols-4",
      focusedId: "t_2",
      zoomedId: "t_2",
    });
    expect((html.match(/data-autotile-pane="t_/g) ?? []).length).toBe(1);
    expect(html).toContain('data-autotile-zoomed="true"');
    expect(html).toContain('data-autotile-slot="2"');
    expect(html).not.toContain('data-autotile-pane="t_1"');
    expect(html).toContain('data-autotile-zoom-chip');
    expect(html).toContain("Zoomed · Esc");
  });

  it("renders the toolbar with tile count chip and auto-focus toggle state", () => {
    const on = renderGrid(panesOf(2), { autoFocus: true });
    expect(on).toContain("data-autotile-toolbar");
    expect(on).toContain("2 / 8 tiled");
    expect(on).toContain("Auto-focus: On");
    expect(on).toContain('data-autotile-autofocus');
    expect(on).toContain('data-on="true"');

    const off = renderGrid(panesOf(2), { autoFocus: false });
    expect(off).toContain("Auto-focus: Off");
    expect(off).toContain('data-on="false"');
  });

  it("labels Exit grid vs Single view based on the grid class", () => {
    expect(renderGrid(panesOf(4), { gridClass: "cols-4" })).toContain(
      "Exit grid",
    );
    expect(renderGrid(panesOf(1), { gridClass: "cols-1" })).toContain(
      "Single view",
    );
    expect(renderGrid(panesOf(1), { gridClass: "cols-1" })).toContain(
      'data-autotile-grid="cols-1"',
    );
  });

  it("never says 'Single view' while a tile is zoomed (N tiles still behind it)", () => {
    // Zoomed 1-of-4: the button must offer to leave the GRID, not pretend
    // the app is in single view.
    const html = renderGrid(panesOf(4), {
      gridClass: "cols-4",
      focusedId: "t_2",
      zoomedId: "t_2",
    });
    expect(html).toContain("Exit grid");
    expect(html).not.toContain("Single view");
  });

  it("marks the grid with is-zoomed while a tile is zoomed", () => {
    const zoomed = renderGrid(panesOf(4), {
      gridClass: "cols-4",
      zoomedId: "t_3",
    });
    expect(zoomed).toContain("autotile-grid cols-4 is-zoomed");
    const normal = renderGrid(panesOf(4), { gridClass: "cols-4" });
    expect(normal).not.toContain("is-zoomed");
  });

  it("names the focused target in the docked composer header", () => {
    const html = renderGrid(panesOf(4), {
      gridClass: "cols-4",
      focusedId: "t_3",
    });
    expect(html).toContain("data-autotile-composer-dock");
    expect(html).toContain("Focused target: → [3] Thread t_3");
    expect(html).toContain("data-test-composer");
    expect(html).toContain("Alt+1..8 focus · Alt+Z zoom · Esc unzoom");
  });

  it("shows the draft-saved chip only for panes with a draft", () => {
    const panes = panesOf(2);
    panes[1].hasDraft = true;
    const html = renderGrid(panes, { focusedId: "t_2" });
    expect(html).toContain("data-autotile-draft-chip");
    expect(html).toContain("draft saved");
  });

  it("exposes the dropzone and reads the thread drag MIME", () => {
    const html = renderGrid(panesOf(2));
    expect(html).toContain("data-autotile-dropzone");
    // The MIME constant must appear in the shipped module for the dropzone
    // read; assert the wiring constant is the one the rail will set.
    expect(AUTOTILE_DRAG_MIME).toBe("application/x-workbench-thread");
  });

  it("renders pane bodies and headers with per-thread live attributes", () => {
    const html = renderGrid(panesOf(2));
    expect((html.match(/data-autotile-head/g) ?? []).length).toBe(2);
    expect((html.match(/data-autotile-body/g) ?? []).length).toBe(2);
    expect(html).toContain("data-autotile-remove=\"t_1\"");
    expect(html).toContain("data-autotile-zoom-btn=\"t_2\"");
  });

  it("renders persisted turn prompts and replies compactly", () => {
    const pane = makePane("t_persist", {
      thread_id: "t_persist",
      messages: [
        {
          id: "m1",
          turn_id: "turn1",
          role: "user",
          text: "run the tests",
          attachments: null,
          created_at: "2026-12-06T00:00:00Z",
        },
        {
          id: "m2",
          turn_id: "turn1",
          role: "assistant",
          text: "**all green**",
          attachments: null,
          created_at: "2026-12-06T00:00:01Z",
        },
      ],
      turns: [
        {
          id: "turn1",
          session_id: null,
          endpoint_id: "local",
          model: "cyber1",
          effort: null,
          access_mode: "unmanaged",
          state: "finished",
          started_at: "2026-12-06T00:00:00Z",
          finished_at: "2026-12-06T00:00:01Z",
          tool_lines: [],
        },
      ],
    });
    const html = renderGrid([pane]);
    expect(html).toContain("run the tests");
    expect(html).toContain("all green");
    expect(html).toContain("data-autotile-turn=\"turn1\"");
  });

  it("shows amber notice chips for pending questions and secrets", () => {
    const panes = panesOf(2);
    panes[0].pendingQuestionsCount = 2;
    panes[1].pendingSecretsCount = 1;
    const html = renderGrid(panes);
    expect(html).toContain("2 questions awaiting reply");
    expect(html).toContain("1 secret needed");
    expect((html.match(/data-autotile-notice/g) ?? []).length).toBe(2);
  });

  it("renders persisted TurnReceipt inside tiled turns with file chips and Review changes action", () => {
    const pane = makePane("t_tile_receipt", {
      thread_id: "t_tile_receipt",
      worktree_head: "abc123",
      messages: [
        {
          id: "m1",
          turn_id: "turn_r1",
          role: "user",
          text: "fix math",
          attachments: null,
          created_at: "2026-12-13T00:00:00Z",
        },
        {
          id: "m2",
          turn_id: "turn_r1",
          role: "assistant",
          text: "Fixed math.js.",
          attachments: null,
          created_at: "2026-12-13T00:00:04Z",
        },
      ],
      turns: [
        {
          id: "turn_r1",
          session_id: "s_101",
          endpoint_id: "local",
          model: "qwen4-35b",
          effort: null,
          access_mode: "standard",
          state: "finished",
          started_at: "2026-12-13T00:00:00Z",
          finished_at: "2026-12-13T00:00:04Z",
          tool_lines: [],
          receipt: {
            files: [{ path: "math.js", additions: 5, deletions: 1, status: "modified" }],
            total_files: 1,
            total_additions: 5,
            total_deletions: 1,
            elapsed_ms: 4200,
            model: "qwen4-35b",
            endpoint_label: "local",
            worktree_head: "abc123",
            attribution: "turn_delta",
            checks: {
              status: "passed",
              summary: "3 tests passed",
              passed_count: 3,
            },
          },
        },
      ],
    });
    const html = renderGrid([pane], {
      onReviewChanges: () => {},
    });
    expect(html).toContain("data-turn-receipt");
    expect(html).toContain("3 tests passed");
    expect(html).toContain('data-receipt-file="math.js"');
    expect(html).toContain("data-receipt-review");
    expect(html).toContain("Review changes");
  });

  it("renders live TurnReceipt in tiled turns and deduplicates once persisted", () => {
    const tid = "t_tile_live_receipt";
    const sid = "s_202";
    const receipt = {
      files: [{ path: "app.ts", additions: 4, deletions: 2, status: "modified" }],
      total_files: 1,
      total_additions: 4,
      total_deletions: 2,
      elapsed_ms: 3100,
      model: "qwen4-35b",
      endpoint_label: "local",
      worktree_head: "head1",
      attribution: "turn_delta" as const,
      checks: {
        status: "failed" as const,
        summary: "1 test failed",
        failed_count: 1,
        tool_call_id: "tc_fail_1",
      },
    };
    try {
      liveStore.clearThread(tid);
      liveStore.applyFrame(tid, {
        seq: 1,
        ts: "2026-12-13T00:00:00Z",
        thread_id: tid,
        session_id: sid,
        kind: "session_started",
        payload: { session_id: sid, model: "qwen4-35b" },
      });
      liveStore.applyFrame(tid, {
        seq: 2,
        ts: "2026-12-13T00:00:03Z",
        thread_id: tid,
        session_id: sid,
        kind: "done",
        payload: { final_text: "Ran checks.", receipt },
      });
      liveStore.applyFrame(tid, {
        seq: 3,
        ts: "2026-12-13T00:00:03Z",
        thread_id: tid,
        session_id: sid,
        kind: "session_stopped",
        payload: { session_id: sid, reason: "completed" },
      });

      // Before REST persistence arrives: live receipt is rendered once.
      const liveHtml = renderGrid([makePane(tid, null)], {
        onReviewChanges: () => {},
      });
      expect((liveHtml.match(/data-turn-receipt=/g) ?? []).length).toBe(1);
      expect(liveHtml).toContain("1 test failed");
      expect(liveHtml).toContain('data-receipt-file="app.ts"');

      // Once REST persistence includes the same session's receipt: rendered once (deduplicated).
      const persistedHtml = renderGrid(
        [
          makePane(tid, {
            thread_id: tid,
            worktree_head: "head1",
            messages: [],
            turns: [
              {
                id: "turn_live_1",
                session_id: sid,
                endpoint_id: "local",
                model: "qwen4-35b",
                effort: null,
                access_mode: "standard",
                state: "finished",
                started_at: "2026-12-13T00:00:00Z",
                finished_at: "2026-12-13T00:00:03Z",
                tool_lines: [],
                receipt,
              },
            ],
          }),
        ],
        { onReviewChanges: () => {} },
      );
      expect((persistedHtml.match(/data-turn-receipt=/g) ?? []).length).toBe(1);
    } finally {
      liveStore.clearThread(tid);
    }
  });

  it("P2 #19: shows calm 'N retried' instead of red 'N failed' when a completed persisted turn recovered via retry", () => {
    const recoveredPane = makePane("t_tile_retried", {
      thread_id: "t_tile_retried",
      messages: [
        {
          id: "m1",
          turn_id: "turn_retried",
          role: "user",
          text: "run tests",
          attachments: null,
          created_at: "2026-12-14T00:00:00Z",
        },
        {
          id: "m2",
          turn_id: "turn_retried",
          role: "assistant",
          text: "All tests pass now.",
          attachments: null,
          created_at: "2026-12-14T00:00:05Z",
        },
      ],
      turns: [
        {
          id: "turn_retried",
          session_id: "s_retried",
          endpoint_id: "local",
          model: "qwen4-35b",
          effort: null,
          access_mode: "standard",
          state: "finished",
          started_at: "2026-12-14T00:00:00Z",
          finished_at: "2026-12-14T00:00:05Z",
          tool_lines: [
            {
              ts: "2026-12-14T00:00:01Z",
              kind: "tool_start",
              payload: {
                call_id: "tc_1",
                tool: "run_command",
                args: { command: "npm test" },
              },
            },
            {
              ts: "2026-12-14T00:00:02Z",
              kind: "tool_end",
              payload: {
                call_id: "tc_1",
                tool: "run_command",
                ok: false,
                summary: "exit 1",
                duration_ms: 400,
              },
            },
            {
              ts: "2026-12-14T00:00:03Z",
              kind: "tool_start",
              payload: {
                call_id: "tc_2",
                tool: "run_command",
                args: { command: "npm test" },
              },
            },
            {
              ts: "2026-12-14T00:00:04Z",
              kind: "tool_end",
              payload: {
                call_id: "tc_2",
                tool: "run_command",
                ok: true,
                summary: "3 passed",
                duration_ms: 350,
              },
            },
          ],
          receipt: {
            files: [{ path: "math.js", additions: 1, deletions: 1, status: "modified" }],
            total_files: 1,
            total_additions: 1,
            total_deletions: 1,
            elapsed_ms: 5000,
            model: "qwen4-35b",
            endpoint_label: "local",
            worktree_head: "abc123",
            attribution: "turn_delta",
            checks: {
              status: "passed",
              summary: "3 tests passed",
              passed_count: 3,
            },
          },
        },
      ],
    });

    const recoveredHtml = renderGrid([recoveredPane]);
    expect(recoveredHtml).toContain("data-tools-recovered");
    expect(recoveredHtml).toContain("1 retried");
    expect(recoveredHtml).not.toContain("data-tools-failed");
    expect(recoveredHtml).not.toContain("1 failed");

    // Unresolved failure (checks failed) still shows red '1 failed'.
    const failedPane = makePane("t_tile_failed", {
      thread_id: "t_tile_failed",
      messages: [],
      turns: [
        {
          id: "turn_failed",
          session_id: "s_failed",
          endpoint_id: "local",
          model: "qwen4-35b",
          effort: null,
          access_mode: "standard",
          state: "finished",
          started_at: "2026-12-14T00:00:00Z",
          finished_at: "2026-12-14T00:00:05Z",
          tool_lines: [
            {
              ts: "2026-12-14T00:00:01Z",
              kind: "tool_start",
              payload: {
                call_id: "tc_f1",
                tool: "run_command",
                args: { command: "npm test" },
              },
            },
            {
              ts: "2026-12-14T00:00:02Z",
              kind: "tool_end",
              payload: {
                call_id: "tc_f1",
                tool: "run_command",
                ok: false,
                summary: "exit 1",
                duration_ms: 400,
              },
            },
          ],
          receipt: {
            files: [],
            total_files: 0,
            total_additions: 0,
            total_deletions: 0,
            elapsed_ms: 5000,
            model: "qwen4-35b",
            endpoint_label: "local",
            worktree_head: "abc123",
            attribution: "turn_delta",
            checks: {
              status: "failed",
              summary: "1 test failed",
              failed_count: 1,
            },
          },
        },
      ],
    });

    const failedHtml = renderGrid([failedPane]);
    expect(failedHtml).toContain("data-tools-failed");
    expect(failedHtml).toContain("1 failed");
    expect(failedHtml).not.toContain("data-tools-recovered");
  });

  it("P2 #19: shows calm '1 retried' for a completed live turn with recovered tool retry before REST reload", () => {
    const tid = "t_tile_live_retried";
    const sid = "s_live_retried";
    try {
      liveStore.clearThread(tid);
      liveStore.applyFrame(tid, {
        seq: 1,
        ts: "2026-12-14T00:00:00Z",
        thread_id: tid,
        session_id: sid,
        kind: "session_started",
        payload: { session_id: sid, model: "qwen4-35b" },
      });
      liveStore.applyFrame(tid, {
        seq: 2,
        ts: "2026-12-14T00:00:01Z",
        thread_id: tid,
        session_id: sid,
        kind: "tool_start",
        payload: { call_id: "c1", tool: "edit_file", args: { path: "math.js" } },
      });
      liveStore.applyFrame(tid, {
        seq: 3,
        ts: "2026-12-14T00:00:02Z",
        thread_id: tid,
        session_id: sid,
        kind: "tool_end",
        payload: { call_id: "c1", tool: "edit_file", ok: false, summary: "mismatch", duration_ms: 80 },
      });
      liveStore.applyFrame(tid, {
        seq: 4,
        ts: "2026-12-14T00:00:03Z",
        thread_id: tid,
        session_id: sid,
        kind: "tool_start",
        payload: { call_id: "c2", tool: "edit_file", args: { path: "math.js" } },
      });
      liveStore.applyFrame(tid, {
        seq: 5,
        ts: "2026-12-14T00:00:04Z",
        thread_id: tid,
        session_id: sid,
        kind: "tool_end",
        payload: { call_id: "c2", tool: "edit_file", ok: true, summary: "updated", duration_ms: 90 },
      });
      liveStore.applyFrame(tid, {
        seq: 6,
        ts: "2026-12-14T00:00:05Z",
        thread_id: tid,
        session_id: sid,
        kind: "done",
        payload: { final_text: "Fixed math.js." },
      });
      liveStore.applyFrame(tid, {
        seq: 7,
        ts: "2026-12-14T00:00:05Z",
        thread_id: tid,
        session_id: sid,
        kind: "session_stopped",
        payload: { session_id: sid, reason: "completed" },
      });

      const html = renderGrid([makePane(tid, null)]);
      expect(html).toContain("data-tools-recovered");
      expect(html).toContain("1 retried");
      expect(html).not.toContain("data-tools-failed");
      expect(html).not.toContain("1 failed");
    } finally {
      liveStore.clearThread(tid);
    }
  });
});

describe("autotileGrid.css theme conformance", () => {
  it("contains zero hardcoded hex colors", () => {
    const hex = GRID_CSS.match(/#[0-9a-fA-F]{3,8}\b/g) ?? [];
    expect(hex).toEqual([]);
  });

  it("uses only locked theme variables and color-mix for color", () => {
    // Every `color:`/`background:`/`border-color:` value must reference a
    // var(--*) token or color-mix() of tokens — no rgb()/hsl() literals.
    const colorDecls =
      GRID_CSS.match(/(?:color|background|border-color|box-shadow):\s*[^;]+;/g) ??
      [];
    for (const decl of colorDecls) {
      expect(
        decl.includes("var(--") ||
          decl.includes("color-mix(") ||
          decl.includes("transparent"),
        `color declaration must use theme tokens: ${decl}`,
      ).toBe(true);
    }
  });

  it("defines all five grid density classes plus narrow-screen fallbacks", () => {
    expect(GRID_CSS).toContain(".autotile-grid.cols-1");
    expect(GRID_CSS).toContain(".autotile-grid.cols-2");
    expect(GRID_CSS).toContain(".autotile-grid.cols-4");
    expect(GRID_CSS).toContain(".autotile-grid.cols-6");
    expect(GRID_CSS).toContain(".autotile-grid.cols-8");
    expect(GRID_CSS).toContain("@media (max-width: 1100px)");
    expect(GRID_CSS).toContain("@media (max-width: 720px)");
    expect(GRID_CSS).toContain("@media (prefers-reduced-motion: reduce)");
  });

  it("gives the zoomed tile the full canvas (1fr), not the 760px cap", () => {
    const rule = /\.autotile-grid\.is-zoomed\s*\{([^}]*)\}/.exec(GRID_CSS);
    expect(rule).not.toBeNull();
    const body = rule![1]!;
    expect(body).toContain("minmax(0, 1fr)");
    expect(body).not.toContain("760px");
  });

  it("expands the cockpit full-bleed inside <main class=\"view\">", () => {
    expect(GRID_CSS).toContain(".view:has(.autotile-shell)");
    const rule = /\.view:has\(\.autotile-shell\)\s*\{([^}]*)\}/.exec(GRID_CSS);
    expect(rule).not.toBeNull();
    const body = rule![1]!;
    expect(body).toContain("overflow: hidden");
    expect(body).toContain("padding: 0");
    expect(body).toContain("gap: 0");
  });
});

// ------------------------------------------------------------- keyboard ---

describe("AutotileGrid keyboard shortcut matching (macOS-safe)", () => {
  const z = AUTOTILE_SHORTCUTS.find((s) => s.code === "KeyZ")!;

  it("registers Alt+Digit1..8 chords with e.key fallbacks", () => {
    for (let i = 1; i <= 8; i++) {
      const sc = AUTOTILE_SHORTCUTS.find((s) => s.code === `Digit${i}`)!;
      expect(sc.key).toBe(String(i));
      expect(sc.allowTyping).toBe(true); // focus works while typing too
      // Physical code wins (any layout), even over a conflicting e.key.
      expect(matchAutotileShortcut({ altKey: true, key: "x", code: `Digit${i}` }, sc)).toBe(true);
      // e.key fallback for layouts without codes.
      expect(matchAutotileShortcut({ altKey: true, key: String(i) }, sc)).toBe(true);
      // A different physical code never matches, whatever e.key says.
      expect(
        matchAutotileShortcut({ altKey: true, key: "1", code: `Digit${i === 1 ? 2 : 1}` }, sc),
      ).toBe(false);
      // A non-digit code never matches a digit chord.
      expect(matchAutotileShortcut({ altKey: true, key: "1", code: "KeyQ" }, sc)).toBe(false);
    }
  });

  it("matches Alt+Z by physical code even when macOS reports the Ω glyph", () => {
    expect(matchAutotileShortcut({ altKey: true, key: "Ω", code: "KeyZ" }, z)).toBe(true);
    expect(matchAutotileShortcut({ altKey: true, key: "z", code: "KeyZ" }, z)).toBe(true);
    expect(matchAutotileShortcut({ altKey: true, key: "z" }, z)).toBe(true);
    // A different physical code never matches, even with a conflicting key.
    expect(matchAutotileShortcut({ altKey: true, key: "z", code: "KeyQ" }, z)).toBe(false);
    expect(matchAutotileShortcut({ altKey: false, key: "z", code: "KeyZ" }, z)).toBe(false);
  });

  it("claims Alt+1..8 anywhere but keeps Alt+Z out of text fields", () => {
    // Pure Node has no HTMLElement, so the typing guard degrades to the
    // non-typing path: the chord still matches (owner-side guard only).
    expect(autotileShortcutMatch({ altKey: true, key: "¡", code: "Digit1" }, null)).toBe(true);
    expect(autotileShortcutMatch({ altKey: true, key: "™", code: "Digit2" }, null)).toBe(true);
    expect(autotileShortcutMatch({ altKey: true, key: "£", code: "Digit4" }, null)).toBe(true);
    expect(autotileShortcutMatch({ altKey: true, key: "¢", code: "Digit8" }, null)).toBe(true);
    expect(autotileShortcutMatch({ altKey: true, key: "z", code: "KeyZ" }, null)).toBe(true);
    // Non-chords fall through to App's modeForAltKey.
    expect(autotileShortcutMatch({ altKey: true, key: "a", code: "KeyA" }, null)).toBe(false);
    expect(autotileShortcutMatch({ altKey: false, key: "1", code: "Digit1" }, null)).toBe(false);
    expect(autotileShortcutMatch({ altKey: true, key: "9", code: "Digit9" }, null)).toBe(false);
  });

  it("claims the digit chords even from a text entry target (focus works anywhere)", () => {
    // allowTyping=true chords bypass the typing-target guard.
    for (let i = 1; i <= 8; i++) {
      const sc = AUTOTILE_SHORTCUTS.find((s) => s.code === `Digit${i}`)!;
      expect(sc.allowTyping).toBe(true);
    }
    expect(z.allowTyping).toBe(false);
  });
});

// ------------------------------------------------- held-decide safety net ---

describe("guardDecideHeld (HeldCardView never freezes on a failed POST)", () => {
  it("resolves false when the owner callback rejects", async () => {
    const guarded = guardDecideHeld(async () => {
      throw new Error("network down");
    });
    await expect(guarded("t_1", "d_1", { verdict: "approve" })).resolves.toBe(false);
  });

  it("propagates the owner's true verdict", async () => {
    const guarded = guardDecideHeld(async () => true);
    await expect(guarded("t_1", "d_1", { verdict: "approve" })).resolves.toBe(true);
  });

  it("treats a void-returning owner as success (legacy callers)", async () => {
    const guarded = guardDecideHeld(() => undefined);
    await expect(guarded("t_1", "d_1", { verdict: "reject" })).resolves.toBe(true);
  });

  it("passes the thread, decision, and body through untouched", async () => {
    let seen: unknown[] = [];
    const guarded = guardDecideHeld(async (tid, did, body) => {
      seen = [tid, did, body];
      return true;
    });
    const body = { verdict: "modify" as const, reason: "no" };
    await guarded("t_9", "d_9", body);
    expect(seen).toEqual(["t_9", "d_9", body]);
  });

  it("never throws synchronously either", async () => {
    const guarded = guardDecideHeld(() => {
      throw new Error("sync boom");
    });
    await expect(guarded("t_1", "d_1", { verdict: "approve" })).resolves.toBe(false);
  });
});
