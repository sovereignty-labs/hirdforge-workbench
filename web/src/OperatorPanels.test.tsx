// Unit tests for the Subagents rail (ChildTasksBar) auto-collapse behavior:
// idle stacks fold to the compact pill, 0->active transitions auto-expand,
// 1->0 transitions auto-collapse, and manual toggles are respected until the
// next active-vs-idle flip.
//
// The repo runs Vitest in the node environment (no jsdom), so state-machine
// assertions exercise the pure resolveSubagentsCollapse transition resolver
// the component's effect delegates to, and markup assertions use
// react-dom/server's renderToStaticMarkup.

import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, describe, expect, it } from "vitest";
import type { ChildTask } from "./api";
import {
  ChildTasksBar,
  resetSubagentsCollapsePreferenceForTests,
  resolveSubagentsCollapse,
} from "./OperatorPanels";

function makeTask(
  id: string,
  state: ChildTask["state"],
): ChildTask {
  return {
    id,
    parent_thread_id: "parent_1",
    parent_session_id: "ps_1",
    project_id: "p_1",
    child_thread_id: `child_${id}`,
    prompt: `do ${id}`,
    state,
    worktree_path: "/tmp/wt",
    branch: "wb/x",
    created_at: "2026-12-10T10:00:00Z",
    updated_at: "2026-12-10T10:01:00Z",
  };
}

describe("ChildTasksBar manual-toggle collapse resolver", () => {
  // Mirrors the effect's transition bookkeeping: a manual toggle updates
  // manualCollapsedRef, and entering a child stream saves THAT value (not the
  // auto-collapse-adjusted `collapsed` state) into prevCollapsedRef, so the
  // return path restores exactly what the operator last chose.
  function simulate(
    events: Array<
      | { kind: "manual"; collapsed: boolean }
      | { kind: "enterChild" }
      | { kind: "returnToParent"; hasActive: boolean }
      | { kind: "evalParent"; hasActive: boolean }
    >,
  ): { collapsed: boolean } {
    let collapsed = true; // idle rail starts auto-collapsed
    let autoCollapsed = true;
    let prevHasActive: boolean | null = false;
    const manualCollapsed = { current: true };
    const prevCollapsed = { current: true };
    const prevViewingChild = { current: false };

    for (const ev of events) {
      if (ev.kind === "manual") {
        manualCollapsed.current = ev.collapsed;
        autoCollapsed = ev.collapsed;
        collapsed = ev.collapsed;
        continue;
      }
      let hasActive: boolean;
      if (ev.kind === "enterChild") {
        hasActive = true;
      } else {
        hasActive = ev.hasActive;
      }
      if (ev.kind === "enterChild" || ev.kind === "returnToParent") {
        if (hasActive) {
          // still viewing the child: force-expand, track live count
          if (prevViewingChild.current) {
            prevHasActive = true;
            collapsed = false;
            continue;
          }
          // transition into the child view
          prevCollapsed.current = manualCollapsed.current;
          prevViewingChild.current = true;
          collapsed = false;
          continue;
        }
        // returning to the parent stream (isViewingChild just went false)
        if (prevViewingChild.current) {
          prevViewingChild.current = false;
          const restored = hasActive ? false : prevCollapsed.current;
          prevHasActive = hasActive;
          manualCollapsed.current = restored;
          autoCollapsed = restored;
          collapsed = restored;
          continue;
        }
      }
      // parent stream: the pure resolver runs
      const next = resolveSubagentsCollapse(
        { collapsed, autoCollapsed, prevHasActive },
        hasActive,
      );
      collapsed = next.collapsed;
      autoCollapsed = next.autoCollapsed;
      prevHasActive = next.prevHasActive;
      manualCollapsed.current = collapsed;
    }
    return { collapsed };
  }

  it("keeps a manually-expanded idle rail expanded through child -> Main", () => {
    // Operator manually expands the idle pill, clicks a child, then Main.
    // The manual expand counts as the saved state (not the idle auto-collapse),
    // so returning re-expands — the component force-expands while viewing a
    // child anyway, so the Main switcher is always reachable.
    const result = simulate([
      { kind: "evalParent", hasActive: false }, // auto-collapse (pill)
      { kind: "manual", collapsed: false }, // operator clicks expand
      { kind: "enterChild" }, // clicks child 1
      { kind: "evalParent", hasActive: false }, // stays on child
      { kind: "returnToParent", hasActive: false }, // clicks Main
    ]);
    expect(result.collapsed).toBe(false); // manual expand survived
  });

  it("returns to the auto-collapsed pill when the rail was never expanded", () => {
    // No manual expand: auto-collapse must re-assert after returning.
    const result = simulate([
      { kind: "evalParent", hasActive: false }, // auto-collapse (pill)
      { kind: "enterChild" }, // clicks child 1
      { kind: "returnToParent", hasActive: false }, // clicks Main
    ]);
    expect(result.collapsed).toBe(true); // back to the compact pill
  });

  it("saves the manual collapse (not the force-expanded state) when entering a child", () => {
    // Operator manually collapses, then a child opens and closes: the saved
    // state must be the manual collapse, so returning stays collapsed.
    const result = simulate([
      { kind: "evalParent", hasActive: true }, // active: expanded
      { kind: "manual", collapsed: true }, // operator collapses
      { kind: "enterChild" }, // child opens (force-expand)
      { kind: "returnToParent", hasActive: false }, // back: idle + saved collapse
    ]);
    expect(result.collapsed).toBe(true);
  });
});

describe("ChildTasksBar auto-collapse resolver", () => {
  it("auto-collapses an idle stack (activeCount === 0)", () => {
    // Fresh component: any idle render folds to the compact pill.
    const next = resolveSubagentsCollapse(
      { collapsed: false, autoCollapsed: false, prevHasActive: null },
      false,
    );
    expect(next.collapsed).toBe(true);
    expect(next.autoCollapsed).toBe(true);
    expect(next.prevHasActive).toBe(false);
  });

  it("auto-expands on the 0 -> 1 active transition", () => {
    // Idle (auto-collapsed) then a task starts running.
    const idle = resolveSubagentsCollapse(
      { collapsed: false, autoCollapsed: false, prevHasActive: null },
      false,
    );
    const active = resolveSubagentsCollapse(idle, true);
    expect(active.collapsed).toBe(false);
    expect(active.autoCollapsed).toBe(false);
    expect(active.prevHasActive).toBe(true);
  });

  it("auto-collapses again on the 1 -> 0 transition", () => {
    const active: Parameters<typeof resolveSubagentsCollapse>[0] = {
      collapsed: false,
      autoCollapsed: false,
      prevHasActive: true,
    };
    const idle = resolveSubagentsCollapse(active, false);
    expect(idle.collapsed).toBe(true);
    expect(idle.autoCollapsed).toBe(true);
    expect(idle.prevHasActive).toBe(false);
  });

  it("respects a manual toggle until the active-vs-idle state flips again", () => {
    // Active stack, operator manually collapses it: while activeCount stays
    // > 0 the effect never fires, and any later evaluation keeps the manual
    // choice (the resolver carries prev.collapsed through).
    const activeCollapsedManually: Parameters<typeof resolveSubagentsCollapse>[0] =
      { collapsed: true, autoCollapsed: false, prevHasActive: true };
    const kept = resolveSubagentsCollapse(activeCollapsedManually, true);
    expect(kept.collapsed).toBe(true); // operator choice kept while active

    const activeExpandedManually: Parameters<typeof resolveSubagentsCollapse>[0] =
      { collapsed: false, autoCollapsed: false, prevHasActive: true };
    expect(resolveSubagentsCollapse(activeExpandedManually, true).collapsed).toBe(false);

    // Idle (auto-collapsed), operator manually expands while idle: the next
    // evaluation stays idle so it collapses again; the auto-expand only fires
    // on the 0->active flip, where prevHasActive === false re-expands.
    const idleManualExpand: Parameters<typeof resolveSubagentsCollapse>[0] = {
      collapsed: false, // operator clicked expand on the pill
      autoCollapsed: false,
      prevHasActive: false,
    };
    expect(resolveSubagentsCollapse(idleManualExpand, false).collapsed).toBe(true); // still idle -> pill
    const flip = resolveSubagentsCollapse(idleManualExpand, true);
    expect(flip.collapsed).toBe(false); // 0 -> active auto-expand
  });
});

describe("Subagents rail session-scoped manual preference", () => {
  beforeEach(() => {
    resetSubagentsCollapsePreferenceForTests();
  });

  it("steady idle honors the manual preference (a manual expand survives remount)", () => {
    // Idle rail auto-collapsed, then the operator manually expands it. A
    // steady-idle evaluation (prevHasActive === false) keeps the manual expand
    // instead of folding back to the pill — this is what a key={parentId}
    // remount or a spurious hasActive pulse must never wipe.
    const steadyIdle = { collapsed: true, autoCollapsed: true, prevHasActive: false };
    const kept = resolveSubagentsCollapse(steadyIdle, false, false);
    expect(kept.collapsed).toBe(false); // manual expand honored
    expect(kept.autoCollapsed).toBe(false); // it is NOT an auto-collapse
    expect(kept.prevHasActive).toBe(false);

    // No preference recorded: steady idle still auto-collapses.
    expect(resolveSubagentsCollapse(steadyIdle, false).collapsed).toBe(true);
  });

  it("real 1 -> 0 auto-collapses even with a stale manual expand preference", () => {
    // Active stack the operator collapsed manually, work finished: the
    // transition always wins over the stale preference.
    const active: Parameters<typeof resolveSubagentsCollapse>[0] = {
      collapsed: false,
      autoCollapsed: false,
      prevHasActive: true,
    };
    const idle = resolveSubagentsCollapse(active, false, false);
    expect(idle.collapsed).toBe(true);
    expect(idle.autoCollapsed).toBe(true);
    expect(idle.prevHasActive).toBe(false);
  });

  it("0 -> 1 transition auto-expands regardless of the manual preference", () => {
    const idle: Parameters<typeof resolveSubagentsCollapse>[0] = {
      collapsed: true,
      autoCollapsed: true,
      prevHasActive: false,
    };
    const active = resolveSubagentsCollapse(idle, true, true);
    expect(active.collapsed).toBe(false);
    expect(active.autoCollapsed).toBe(false);
    expect(active.prevHasActive).toBe(true);
  });

  it("clears the preference on a real active-vs-idle flip (manual expand lost to transitions)", () => {
    // Simulate the effect's session-scoped bookkeeping: a manual expand sets
    // the preference; the next real 0 -> >0 flip deletes it, and the following
    // 1 -> 0 collapse is not overridden by a stale preference.
    const pref = new Map<string, boolean>();
    const parentId = "parent_1";
    type CollapseState = Parameters<typeof resolveSubagentsCollapse>[0];

    const evaluate = (
      prev: CollapseState,
      hasActive: boolean,
    ): ReturnType<typeof resolveSubagentsCollapse> => {
      const manualPref = pref.get(parentId);
      const next = resolveSubagentsCollapse(prev, hasActive, manualPref);
      if (
        next.prevHasActive !== null &&
        manualPref !== undefined &&
        manualPref !== next.prevHasActive
      ) {
        pref.delete(parentId);
      }
      return next;
    };

    // Idle auto-collapse, then operator manually expands.
    let state: CollapseState = { collapsed: true, autoCollapsed: true, prevHasActive: null };
    state = evaluate(state, false); // pill
    pref.set(parentId, false); // manual expand
    state = { collapsed: false, autoCollapsed: false, prevHasActive: false };

    // Spurious steady-idle pulse: preference keeps the rail expanded.
    state = evaluate(state, false);
    expect(state.collapsed).toBe(false);
    expect(pref.has(parentId)).toBe(true);

    // Real 0 -> 1 flip: transition wins and the preference is cleared.
    state = evaluate(state, true);
    expect(state.collapsed).toBe(false); // auto-expand
    expect(pref.has(parentId)).toBe(false);

    // Real 1 -> 0 flip: auto-collapse, no stale preference in the way.
    state = evaluate(state, false);
    expect(state.collapsed).toBe(true);
    expect(pref.has(parentId)).toBe(false);
  });
});

describe("ChildTasksBar markup", () => {
  it("renders the expanded rail with data-subagents-collapsed for active work", () => {
    const html = renderToStaticMarkup(
      <ChildTasksBar
        tasks={[makeTask("t1", "running"), makeTask("t2", "done")]}
        parentThreadId="parent_1"
        onOpenThread={() => {}}
        onCancelTask={async () => {}}
      />,
    );
    expect(html).toContain("data-subagents-collapsed=\"false\"");
    expect(html).toContain("data-child-tasks-bar");
    expect(html).toContain('data-child-tasks-collapse');
    expect(html).toContain('aria-expanded="true"');
    // The live running task is visible & cancellable; done tasks live in the
    // (closed by default) Archive drawer, so their rows are not in the strip.
    expect(html).toContain('data-cancel-child-task="t1"');
    expect(html).toContain('data-child-task-state="running"');
    expect(html).not.toContain('data-child-task-state="done"');
  });
});