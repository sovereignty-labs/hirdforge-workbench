import { afterEach, describe, expect, it, vi } from "vitest";
import type { ChildTask } from "./api";
import { emptyLive, type LiveState } from "./liveState";
import {
  DISMISSED_FAILED_STORAGE_KEY,
  SUBAGENT_FAILURE_ATTENTION_WINDOW_MS,
  buildProjectSidebarTree,
  formatLanePill,
  isSubagentThread,
  loadDismissedFailedSubagents,
  resolveSubagentStatus,
  saveDismissedFailedSubagents,
  type SidebarThread,
  type SubagentRuntimeSignals,
} from "./subagentTree";

function mkThread(
  id: string,
  overrides: Partial<SidebarThread> = {},
): SidebarThread {
  return {
    id,
    project_id: "p_1",
    title: `Thread ${id}`,
    branch: `wb/p_1/${id}`,
    base_branch: "main",
    worktree_path: `/tmp/${id}`,
    session: null,
    created_at: "2026-12-05T00:00:00Z",
    archived_at: null,
    parent_thread_id: null,
    launched_by_thread_id: null,
    ...overrides,
  };
}

function mkChildTask(
  childThreadId: string,
  parentThreadId: string,
  state: ChildTask["state"],
  overrides: Partial<ChildTask> = {},
): ChildTask {
  return {
    id: `ct_${childThreadId}`,
    parent_thread_id: parentThreadId,
    parent_session_id: "s_parent",
    project_id: "p_1",
    child_thread_id: childThreadId,
    prompt: "work",
    state,
    worktree_path: `/tmp/${childThreadId}`,
    branch: `wb/p_1/${childThreadId}`,
    created_at: "2026-12-05T00:00:00Z",
    updated_at: "2026-12-05T00:00:00Z",
    ...overrides,
  };
}

// Fixtures are created at 2026-12-05T00:00:00Z; "now" is 10 minutes later so
// synthetic failures are fresh unless a test ages them on purpose.
const FIXTURE_NOW_MS = Date.parse("2026-12-05T00:10:00Z");

function mkSignals(
  overrides: Partial<SubagentRuntimeSignals> = {},
): SubagentRuntimeSignals {
  return {
    live: {},
    childTasks: {},
    secretReqs: {},
    userQuestions: {},
    queued: {},
    selectedThreadId: null,
    nowMs: FIXTURE_NOW_MS,
    ...overrides,
  };
}

describe("subagentTree", () => {
  it("shows task(...) children while queued/running and hides them on clean completion or cancel", () => {
    const parent = mkThread("t_parent");
    const queuedKid = mkThread("t_queued", {
      parent_thread_id: "t_parent",
      is_subagent: true,
      subagent_status: "queued",
    });
    const runningKid = mkThread("t_running", {
      parent_thread_id: "t_parent",
      is_subagent: true,
      session: { id: "s1", status: "running", started_at: "2026-12-05T00:00:00Z", model: "swarm1" },
    });
    const doneKid = mkThread("t_done", {
      parent_thread_id: "t_parent",
      is_subagent: true,
      subagent_status: "done",
      last_session_status: "finished",
    });
    const cancelledKid = mkThread("t_cancel", {
      parent_thread_id: "t_parent",
      is_subagent: true,
      subagent_status: "cancelled",
    });

    const tree = buildProjectSidebarTree(
      [parent, queuedKid, runningKid, doneKid, cancelledKid],
      true,
      mkSignals({
        childTasks: {
          t_parent: [
            mkChildTask("t_queued", "t_parent", "queued", { squad_role: "local-swarm1" }),
            mkChildTask("t_running", "t_parent", "running", { squad_role: "local-dense2" }),
            mkChildTask("t_done", "t_parent", "done"),
            mkChildTask("t_cancel", "t_parent", "cancelled"),
          ],
        },
      }),
    );

    expect(tree).toHaveLength(1);
    expect(tree[0].thread.id).toBe("t_parent");
    expect(tree[0].activeDescendantCount).toBe(2);
    expect(tree[0].children.map((c) => [c.thread.id, c.status, c.depth, c.lanePill])).toEqual([
      ["t_queued", "queued", 1, "swarm1"],
      ["t_running", "running", 1, "dense2"],
    ]);
  });

  it("shows thread_launch(...) workers while running and auto-hides on clean finish", () => {
    const parent = mkThread("t_main");
    const liveWorker = mkThread("t_w1", {
      launched_by_thread_id: "t_main",
      model_override: "swarm1",
      session: { id: "s_w1", status: "running", started_at: "2026-12-05T00:00:00Z", model: "swarm1" },
    });
    const finishedWorker = mkThread("t_w2", {
      launched_by_thread_id: "t_main",
      subagent_status: "done",
      last_session_status: "finished",
    });

    const tree = buildProjectSidebarTree([parent, liveWorker, finishedWorker], true, mkSignals());
    expect(tree).toHaveLength(1);
    expect(tree[0].children.map((c) => c.thread.id)).toEqual(["t_w1"]);
    expect(tree[0].children[0].status).toBe("running");
    expect(tree[0].children[0].lanePill).toBe("swarm1");
  });

  it("supports multi-level nesting (parent -> QB -> workers) and keeps idle QB visible while workers run", () => {
    const root = mkThread("t_root");
    const qb = mkThread("t_qb", {
      launched_by_thread_id: "t_root",
      subagent_status: "idle",
    });
    const w1 = mkThread("t_w1", {
      launched_by_thread_id: "t_qb",
      session: { id: "s1", status: "running", started_at: "2026-12-05T00:00:00Z", model: "swarm1" },
    });
    const w2 = mkThread("t_w2", {
      parent_thread_id: "t_qb",
      subagent_status: "queued",
    });

    const tree = buildProjectSidebarTree([root, qb, w1, w2], true, mkSignals());
    expect(tree).toHaveLength(1);
    expect(tree[0].activeDescendantCount).toBe(2);
    expect(tree[0].children).toHaveLength(1);
    const qbNode = tree[0].children[0];
    expect(qbNode.thread.id).toBe("t_qb");
    expect(qbNode.depth).toBe(1);
    expect(qbNode.children.map((c) => [c.thread.id, c.depth])).toEqual([
      ["t_w1", 2],
      ["t_w2", 2],
    ]);
  });

  it("gracefully falls back to top-level for cross-project launches (meta -> workbench QB -> workers)", () => {
    const crossQb = mkThread("t_qb", {
      project_id: "p_wb",
      launched_by_thread_id: "t_meta_other_project",
      subagent_status: "idle",
    });
    const worker = mkThread("t_w1", {
      project_id: "p_wb",
      launched_by_thread_id: "t_qb",
      session: { id: "s1", status: "running", started_at: "2026-12-05T00:00:00Z", model: "flash1" },
    });

    // While worker runs, cross-project QB appears at depth 0 with worker nested at depth 1
    // even when project is NOT selected!
    const unselectedTree = buildProjectSidebarTree([crossQb, worker], false, mkSignals());
    expect(unselectedTree).toHaveLength(1);
    expect(unselectedTree[0].thread.id).toBe("t_qb");
    expect(unselectedTree[0].depth).toBe(0);
    expect(unselectedTree[0].isSubagent).toBe(true);
    expect(unselectedTree[0].children.map((c) => [c.thread.id, c.depth, c.lanePill])).toEqual([
      ["t_w1", 1, "flash1"],
    ]);

    // Once both QB and worker finish cleanly, both disappear!
    const doneQb = mkThread("t_qb", {
      project_id: "p_wb",
      launched_by_thread_id: "t_meta_other_project",
      subagent_status: "done",
    });
    const doneWorker = mkThread("t_w1", {
      project_id: "p_wb",
      launched_by_thread_id: "t_qb",
      subagent_status: "done",
    });
    const afterDone = buildProjectSidebarTree([doneQb, doneWorker], true, mkSignals());
    expect(afterDone).toHaveLength(0);
  });

  it("retains failed, held, pending-question, and pending-secret subagents until resolved or dismissed", () => {
    const parent = mkThread("t_p");
    const failedRest = mkThread("t_fail_rest", {
      launched_by_thread_id: "t_p",
      subagent_status: "failed",
      last_session_status: "error",
    });
    const failedLive = mkThread("t_fail_live", {
      launched_by_thread_id: "t_p",
    });
    const heldKid = mkThread("t_held", {
      parent_thread_id: "t_p",
      pending_decision_count: 1,
    });
    const qKid = mkThread("t_q", {
      launched_by_thread_id: "t_p",
      pending_question_count: 1,
    });
    const secKid = mkThread("t_sec", {
      launched_by_thread_id: "t_p",
      pending_secret_count: 1,
    });

    const liveFailState: LiveState = {
      ...emptyLive(),
      transcript: {
        ...emptyLive().transcript,
        stopped: { session_id: "s_err", reason: "error" },
      },
    };

    const tree = buildProjectSidebarTree(
      [parent, failedRest, failedLive, heldKid, qKid, secKid],
      true,
      mkSignals({
        live: { t_fail_live: liveFailState },
      }),
    );

    expect(tree[0].anyHeld).toBe(true);
    expect(tree[0].anyQuestion).toBe(true);
    expect(tree[0].anySecret).toBe(true);
    expect(tree[0].anyFailed).toBe(true);
    expect(tree[0].children.map((c) => [c.thread.id, c.status])).toEqual([
      ["t_fail_rest", "failed"],
      ["t_fail_live", "failed"],
      ["t_held", "held"],
      ["t_q", "waiting"],
      ["t_sec", "waiting"],
    ]);

    // Dismissing a failed subagent hides it cleanly.
    const dismissedTree = buildProjectSidebarTree(
      [parent, failedRest, failedLive],
      true,
      mkSignals({
        live: { t_fail_live: liveFailState },
        dismissedFailedIds: new Set(["t_fail_rest"]),
      }),
    );
    expect(dismissedTree[0].children.map((c) => c.thread.id)).toEqual(["t_fail_live"]);
  });

  it("keeps a completed subagent visible only while currently selected", () => {
    const parent = mkThread("t_p");
    const doneKid = mkThread("t_done", {
      parent_thread_id: "t_p",
      subagent_status: "done",
    });

    const whileSelected = buildProjectSidebarTree(
      [parent, doneKid],
      true,
      mkSignals({ selectedThreadId: "t_done" }),
    );
    expect(whileSelected[0].children.map((c) => c.thread.id)).toEqual(["t_done"]);
    expect(whileSelected[0].selectedInSubtree).toBe(true);

    const afterDeselect = buildProjectSidebarTree(
      [parent, doneKid],
      true,
      mkSignals({ selectedThreadId: "t_p" }),
    );
    expect(afterDeselect[0].children).toHaveLength(0);
  });

  it("keeps parent selectedInSubtree true when inspecting a visible child or a completed child only in childTasks", () => {
    const parent = mkThread("t_p");
    const runningKid = mkThread("t_run", {
      parent_thread_id: "t_p",
      subagent_status: "running",
    });

    // (a) Selected visible child keeps parent.selectedInSubtree === true alongside the child node.
    const withVisibleChild = buildProjectSidebarTree(
      [parent, runningKid],
      true,
      mkSignals({ selectedThreadId: "t_run" }),
    );
    expect(withVisibleChild[0].children.map((c) => c.thread.id)).toEqual(["t_run"]);
    expect(withVisibleChild[0].children[0].selectedInSubtree).toBe(true);
    expect(withVisibleChild[0].selectedInSubtree).toBe(true);

    // (b) Completed child present only in signals.childTasks[parent.id] (absent from projectThreads)
    // still marks parent.selectedInSubtree === true.
    const onlyInChildTasks = buildProjectSidebarTree(
      [parent],
      true,
      mkSignals({
        selectedThreadId: "t_done_remote",
        childTasks: {
          t_p: [mkChildTask("t_done_remote", "t_p", "done")],
        },
      }),
    );
    expect(onlyInChildTasks).toHaveLength(1);
    expect(onlyInChildTasks[0].children).toHaveLength(0);
    expect(onlyInChildTasks[0].selectedInSubtree).toBe(true);
  });

  it("handles self-parent and multi-node cycles without infinite recursion", () => {
    const selfCycle = mkThread("t_self", {
      parent_thread_id: "t_self",
      subagent_status: "running",
    });
    const a = mkThread("t_a", {
      launched_by_thread_id: "t_b",
      subagent_status: "running",
    });
    const b = mkThread("t_b", {
      launched_by_thread_id: "t_a",
      subagent_status: "running",
    });
    const c1 = mkThread("t_c1", {
      launched_by_thread_id: "t_c3",
      subagent_status: "running",
    });
    const c2 = mkThread("t_c2", {
      launched_by_thread_id: "t_c1",
      subagent_status: "running",
    });
    const c3 = mkThread("t_c3", {
      launched_by_thread_id: "t_c2",
      subagent_status: "running",
    });

    const tree = buildProjectSidebarTree([selfCycle, a, b, c1, c2, c3], true, mkSignals());
    const collectIds = (nodes: typeof tree): string[] =>
      nodes.flatMap((n) => [n.thread.id, ...collectIds(n.children)]);
    const allIds = collectIds(tree);
    expect(allIds.sort()).toEqual(["t_a", "t_b", "t_c1", "t_c2", "t_c3", "t_self"]);
  });

  it("excludes archived subagents even if their last status was failed", () => {
    const parent = mkThread("t_p");
    const archivedFail = mkThread("t_af", {
      launched_by_thread_id: "t_p",
      subagent_status: "failed",
      archived_at: "2026-12-05T01:00:00Z",
    });
    const tree = buildProjectSidebarTree([parent, archivedFail], true, mkSignals());
    expect(tree[0].children).toHaveLength(0);
  });

  it("filters unselected projects to live or attention-needed clusters only", () => {
    const idleRoot = mkThread("t_idle");
    const parentWithActiveKid = mkThread("t_parent");
    const activeKid = mkThread("t_kid", {
      parent_thread_id: "t_parent",
      subagent_status: "running",
    });
    const parentWithFailedKid = mkThread("t_parent_fail");
    const failedKid = mkThread("t_fail_kid", {
      launched_by_thread_id: "t_parent_fail",
      subagent_status: "failed",
    });

    const tree = buildProjectSidebarTree(
      [idleRoot, parentWithActiveKid, activeKid, parentWithFailedKid, failedKid],
      false,
      mkSignals(),
    );
    // A failed subagent never blows an unselected project open; only live /
    // blocking work does.
    expect(tree.map((n) => n.thread.id)).toEqual(["t_parent"]);
  });

  it("formats concise lane pills from squad_role or model", () => {
    expect(formatLanePill(mkThread("t1", { squad_role: "local-swarm1" }))).toBe("swarm1");
    expect(formatLanePill(mkThread("t2", { squad_role: "local-swarm2" }))).toBe("swarm2");
    expect(formatLanePill(mkThread("t3", { squad_role: "local-flash1" }))).toBe("flash1");
    expect(formatLanePill(mkThread("t4", { squad_role: "local-dense2" }))).toBe("dense2");
    expect(
      formatLanePill(mkThread("t5", { model_override: "opencode-go/deepseek-v4.1-flash" })),
    ).toBe("deepseek-v4.1-f…");
    expect(formatLanePill(mkThread("t6"))).toBeNull();
  });

  it("respects hydrated SSE cleared held state over stale REST pending_decision_count, while preserving REST held/queued when only emptyLive() is seeded", () => {
    const worker = mkThread("t_w", {
      launched_by_thread_id: "t_p",
      pending_decision_count: 1,
      subagent_status: "done",
    });
    // Before /held hydrates, emptyLive() must NOT mask REST pending_decision_count.
    const unhydrated = resolveSubagentStatus(
      worker,
      mkSignals({ live: { t_w: emptyLive() } }),
    );
    expect(unhydrated.held).toBe(true);
    expect(unhydrated.status).toBe("held");

    // Once /held hydrates with no pending decisions, SSE truth wins.
    const clearedLive: LiveState = { ...emptyLive(), held: false, heldHydrated: true };
    const resolved = resolveSubagentStatus(
      worker,
      mkSignals({ live: { t_w: clearedLive } }),
    );
    expect(resolved.held).toBe(false);
    expect(resolved.status).toBe("done");
    expect(isSubagentThread(worker)).toBe(true);

    // Queued task subagent stays visible even after refreshThreads seeds emptyLive().
    const queuedKid = mkThread("t_q", {
      parent_thread_id: "t_p",
      subagent_status: "queued",
    });
    const qResolved = resolveSubagentStatus(
      queuedKid,
      mkSignals({ live: { t_q: emptyLive() } }),
    );
    expect(qResolved.status).toBe("queued");
  });

  it("maps subagents interrupted by server shutdown to cancelled and hides them", () => {
    const parent = mkThread("t_p");
    const interrupted = mkThread("t_shut", {
      launched_by_thread_id: "t_p",
      subagent_status: "failed", // stale pre-fix server answer
    });
    const shutLive: LiveState = {
      ...emptyLive(),
      transcript: {
        ...emptyLive().transcript,
        stopped: { session_id: "s_shut", reason: "stopped_by_server_shutdown" },
      },
    };
    const signals = mkSignals({ live: { t_shut: shutLive } });
    expect(resolveSubagentStatus(interrupted, signals).status).toBe("cancelled");
    const tree = buildProjectSidebarTree([parent, interrupted], true, signals);
    expect(tree[0].children).toHaveLength(0);

    // A task the server relabelled cancelled (its session was restart-interrupted)
    // is not resurrected as failed by the failed child-task row.
    const restarted = mkThread("t_restart", {
      parent_thread_id: "t_p",
      subagent_status: "cancelled",
      last_session_status: "error",
    });
    const res = resolveSubagentStatus(
      restarted,
      mkSignals({ childTasks: { t_p: [mkChildTask("t_restart", "t_p", "failed")] } }),
    );
    expect(res.status).toBe("cancelled");
  });

  it("surfaces a fresh failure but ages out a stale one, keeping it while selected", () => {
    const parent = mkThread("t_p");
    const fresh = mkThread("t_fresh", {
      launched_by_thread_id: "t_p",
      subagent_status: "failed",
      last_session_finished_at: "2026-12-05T00:05:00Z",
    });
    const stale = mkThread("t_stale", {
      launched_by_thread_id: "t_p",
      subagent_status: "failed",
      last_session_finished_at: "2026-12-04T20:00:00Z",
    });
    const staleCreatedOnly = mkThread("t_stale_created", {
      launched_by_thread_id: "t_p",
      subagent_status: "failed",
      created_at: "2026-12-01T00:00:00Z",
    });
    const all = [parent, fresh, stale, staleCreatedOnly];

    const tree = buildProjectSidebarTree(all, true, mkSignals());
    expect(tree[0].children.map((c) => [c.thread.id, c.status])).toEqual([
      ["t_fresh", "failed"],
    ]);
    expect(tree[0].anyFailed).toBe(true);

    // The window edge is inclusive; one ms past it hides.
    const edgeThread = mkThread("t_edge", {
      launched_by_thread_id: "t_p",
      subagent_status: "failed",
      last_session_finished_at: new Date(
        FIXTURE_NOW_MS - SUBAGENT_FAILURE_ATTENTION_WINDOW_MS,
      ).toISOString(),
    });
    expect(
      buildProjectSidebarTree([parent, edgeThread], true, mkSignals())[0].children,
    ).toHaveLength(1);
    expect(
      buildProjectSidebarTree(
        [parent, edgeThread],
        true,
        mkSignals({ nowMs: FIXTURE_NOW_MS + 1 }),
      )[0].children,
    ).toHaveLength(0);

    // Selecting a stale failure keeps it reachable.
    const selected = buildProjectSidebarTree(
      all,
      true,
      mkSignals({ selectedThreadId: "t_stale" }),
    );
    expect(selected[0].children.map((c) => c.thread.id)).toEqual(["t_fresh", "t_stale"]);

    // A failure observed live in this browser session is fresh whatever its age.
    const liveErr: LiveState = {
      ...emptyLive(),
      transcript: {
        ...emptyLive().transcript,
        stopped: { session_id: "s_e", reason: "error" },
      },
    };
    const liveTree = buildProjectSidebarTree(
      all,
      true,
      mkSignals({ live: { t_stale: liveErr } }),
    );
    expect(liveTree[0].children.map((c) => c.thread.id)).toEqual(["t_fresh", "t_stale"]);

    // Dismissed fresh failures stay hidden.
    const dismissed = buildProjectSidebarTree(
      all,
      true,
      mkSignals({ dismissedFailedIds: new Set(["t_fresh"]) }),
    );
    expect(dismissed[0].children).toHaveLength(0);
  });

  it("uses the child task's updated_at when the thread carries no failure timestamp", () => {
    const parent = mkThread("t_p");
    const kid = mkThread("t_kid", {
      parent_thread_id: "t_p",
      created_at: "2026-12-01T00:00:00Z",
    });
    const staleTask = mkChildTask("t_kid", "t_p", "failed", {
      updated_at: "2026-12-01T00:01:00Z",
    });
    const freshTask = mkChildTask("t_kid", "t_p", "failed", {
      updated_at: "2026-12-05T00:08:00Z",
    });
    expect(
      buildProjectSidebarTree(
        [parent, kid],
        true,
        mkSignals({ childTasks: { t_p: [staleTask] } }),
      )[0].children,
    ).toHaveLength(0);
    expect(
      buildProjectSidebarTree(
        [parent, kid],
        true,
        mkSignals({ childTasks: { t_p: [freshTask] } }),
      )[0].children,
    ).toHaveLength(1);
  });

  it("does not open an unselected project for failed subagents, only live or blocking work", () => {
    const failRoot = mkThread("t_root_fail");
    const failKid = mkThread("t_fk", {
      launched_by_thread_id: "t_root_fail",
      subagent_status: "failed",
    });
    const heldRoot = mkThread("t_root_held");
    const heldKid = mkThread("t_hk", {
      launched_by_thread_id: "t_root_held",
      pending_decision_count: 1,
    });
    const failedRootSelf = mkThread("t_self", {
      launched_by_thread_id: "t_elsewhere",
      subagent_status: "failed",
    });
    const tree = buildProjectSidebarTree(
      [failRoot, failKid, heldRoot, heldKid, failedRootSelf],
      false,
      mkSignals(),
    );
    expect(tree.map((n) => n.thread.id)).toEqual(["t_root_held"]);
  });

  describe("dismissed-failed persistence", () => {
    afterEach(() => {
      vi.unstubAllGlobals();
    });

    function stubStorage(initial: Record<string, string> = {}) {
      const store = new Map(Object.entries(initial));
      vi.stubGlobal("localStorage", {
        getItem: (k: string) => store.get(k) ?? null,
        setItem: (k: string, v: string) => void store.set(k, v),
        removeItem: (k: string) => void store.delete(k),
      });
      return store;
    }

    it("round-trips ids and caps the stored set at 200 newest entries", () => {
      const store = stubStorage();
      const ids = new Set<string>();
      for (let i = 0; i < 250; i++) ids.add(`t_${i}`);
      saveDismissedFailedSubagents(ids);
      const saved = JSON.parse(store.get(DISMISSED_FAILED_STORAGE_KEY) ?? "[]") as string[];
      expect(saved).toHaveLength(200);
      expect(saved[199]).toBe("t_249");
      const loaded = loadDismissedFailedSubagents();
      expect(loaded.size).toBe(200);
      expect(loaded.has("t_249")).toBe(true);
      expect(loaded.has("t_0")).toBe(false);
    });

    it("ignores corrupt payloads and restricted storage", () => {
      stubStorage({ [DISMISSED_FAILED_STORAGE_KEY]: "{not json" });
      expect(loadDismissedFailedSubagents().size).toBe(0);
      stubStorage({ [DISMISSED_FAILED_STORAGE_KEY]: JSON.stringify({ a: 1 }) });
      expect(loadDismissedFailedSubagents().size).toBe(0);
      stubStorage({ [DISMISSED_FAILED_STORAGE_KEY]: JSON.stringify(["t_a", 7, "", "t_b"]) });
      expect([...loadDismissedFailedSubagents()]).toEqual(["t_a", "t_b"]);

      const boom = () => {
        throw new Error("SecurityError");
      };
      vi.stubGlobal("localStorage", { getItem: boom, setItem: boom });
      expect(loadDismissedFailedSubagents().size).toBe(0);
      expect(() => saveDismissedFailedSubagents(new Set(["t_a"]))).not.toThrow();
    });
  });
});
