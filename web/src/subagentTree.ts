import type { ChildTask, Thread } from "./api";
import { isThreadLive, isThreadWorking } from "./threadState";

export interface SubagentLiveLike {
  session: { id: string; status: string; model: string; started_at?: string } | null;
  held: boolean;
  heldHydrated?: boolean;
  stoppedReason?: string | null;
  transcript?: {
    stopped?: { session_id: string; reason: string } | null;
  };
}

/** A failed subagent only demands attention this long after it failed. */
export const SUBAGENT_FAILURE_ATTENTION_WINDOW_MS = 30 * 60 * 1000;

export const DISMISSED_FAILED_STORAGE_KEY = "wb.dismissedFailedSubagents";
const DISMISSED_FAILED_MAX = 200;

/** Reads the persisted dismissed-failed set; any storage/parse fault yields an empty set. */
export function loadDismissedFailedSubagents(): Set<string> {
  try {
    const raw = localStorage.getItem(DISMISSED_FAILED_STORAGE_KEY);
    if (!raw) return new Set();
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return new Set();
    return new Set(
      parsed
        .filter((v): v is string => typeof v === "string" && v !== "")
        .slice(-DISMISSED_FAILED_MAX),
    );
  } catch {
    return new Set();
  }
}

/** Persists the set, keeping only the newest 200 ids. Restricted storage is ignored. */
export function saveDismissedFailedSubagents(ids: ReadonlySet<string>): void {
  try {
    const arr = Array.from(ids).slice(-DISMISSED_FAILED_MAX);
    localStorage.setItem(DISMISSED_FAILED_STORAGE_KEY, JSON.stringify(arr));
  } catch {
    // Restricted/quota-exceeded storage: dismissal stays session-only.
  }
}

export type SubagentStatus =
  | "queued"
  | "running"
  | "held"
  | "waiting"
  | "failed"
  | "cancelled"
  | "done"
  | "idle";

export interface SubagentThreadMeta {
  is_subagent?: boolean;
  auto_hide_on_complete?: boolean;
  subagent_status?: SubagentStatus;
  pending_decision_count?: number;
  pending_secret_count?: number;
  squad_role?: string;
  last_session_status?: string;
  last_session_model?: string;
  last_session_finished_at?: string;
}

export type SidebarThread = Thread & SubagentThreadMeta;

export interface SubagentRuntimeSignals {
  live: Record<string, SubagentLiveLike | undefined>;
  childTasks: Record<string, ChildTask[] | undefined>;
  secretReqs: Record<string, { status: string }[] | undefined>;
  userQuestions: Record<string, { status: string }[] | undefined>;
  queued: Record<string, unknown[] | undefined>;
  selectedThreadId: string | null;
  dismissedFailedIds?: ReadonlySet<string>;
  /** Clock for the failure-recency window; defaults to Date.now(). */
  nowMs?: number;
}

export interface SidebarTreeNode {
  thread: SidebarThread;
  depth: number;
  isSubagent: boolean;
  status: SubagentStatus;
  lanePill: string | null;
  held: boolean;
  secretPending: boolean;
  questionPending: boolean;
  children: SidebarTreeNode[];
  activeDescendantCount: number;
  anyHeld: boolean;
  anySecret: boolean;
  anyQuestion: boolean;
  anyFailed: boolean;
  selectedInSubtree: boolean;
}

export function isSubagentThread(thread: SidebarThread): boolean {
  return Boolean(
    thread.is_subagent ||
      thread.parent_thread_id ||
      thread.launched_by_thread_id,
  );
}

export function parentLinkId(thread: SidebarThread): string | null {
  return thread.parent_thread_id || thread.launched_by_thread_id || null;
}

export function isActiveSubagentStatus(status: SubagentStatus): boolean {
  return (
    status === "queued" ||
    status === "running" ||
    status === "held" ||
    status === "waiting"
  );
}

export function findChildTaskForThread(
  thread: SidebarThread,
  childTasks: Record<string, ChildTask[] | undefined>,
): ChildTask | undefined {
  if (thread.parent_thread_id) {
    const underParent = childTasks[thread.parent_thread_id];
    if (underParent) {
      const hit = underParent.find((ct) => ct.child_thread_id === thread.id);
      if (hit) return hit;
    }
  }
  for (const list of Object.values(childTasks)) {
    if (!list) continue;
    const hit = list.find((ct) => ct.child_thread_id === thread.id);
    if (hit) return hit;
  }
  return undefined;
}

export function resolveSubagentStatus(
  thread: SidebarThread,
  signals: SubagentRuntimeSignals,
): {
  status: SubagentStatus;
  held: boolean;
  secretPending: boolean;
  questionPending: boolean;
  childTask?: ChildTask;
} {
  const tLive = signals.live[thread.id];
  const held =
    tLive?.held === true
      ? true
      : tLive?.heldHydrated
        ? false
        : (thread.pending_decision_count ?? 0) > 0 ||
          thread.subagent_status === "held";

  const secretList = signals.secretReqs[thread.id];
  const secretPending =
    secretList !== undefined
      ? secretList.some((r) => r.status === "pending")
      : (thread.pending_secret_count ?? 0) > 0;

  const questionList = signals.userQuestions[thread.id];
  const questionPending =
    questionList !== undefined
      ? questionList.some((q) => q.status === "pending")
      : (thread.pending_question_count ?? 0) > 0;

  const childTask = findChildTaskForThread(thread, signals.childTasks);
  const working = isThreadWorking(signals.live, thread);
  const hasQueued =
    (signals.queued[thread.id]?.length ?? 0) > 0 ||
    (thread.queued_message_count ?? 0) > 0;
  const stoppedReason =
    tLive?.stoppedReason ?? tLive?.transcript?.stopped?.reason;

  let status: SubagentStatus;
  if (held) {
    status = "held";
  } else if (questionPending || secretPending) {
    status = "waiting";
  } else if (working) {
    status = "running";
  } else if (childTask?.state === "running") {
    status = "running";
  } else if (!stoppedReason && thread.subagent_status === "running") {
    status = "running";
  } else if (childTask?.state === "queued" || hasQueued) {
    status = "queued";
  } else if (!stoppedReason && thread.subagent_status === "queued") {
    status = "queued";
  } else if (
    childTask?.state === "failed" &&
    stoppedReason !== "stopped_by_server_shutdown" &&
    !(thread.subagent_status === "cancelled" && stoppedReason !== "error")
  ) {
    // A task the server already relabelled cancelled (its own session was
    // interrupted by a restart/shutdown) is not a real failure.
    status = "failed";
  } else if (stoppedReason === "stopped_by_server_shutdown") {
    // A deploy/restart interrupted the session: nothing broke in the work.
    status = "cancelled";
  } else if (tLive?.session?.status === "error" || stoppedReason === "error") {
    status = "failed";
  } else if (
    thread.subagent_status === "failed" ||
    (thread.last_session_status === "error" &&
      thread.subagent_status !== "cancelled")
  ) {
    status = "failed";
  } else if (
    childTask?.state === "cancelled" ||
    thread.subagent_status === "cancelled" ||
    stoppedReason === "stopped_by_operator"
  ) {
    status = "cancelled";
  } else if (
    childTask?.state === "done" ||
    thread.subagent_status === "done" ||
    thread.last_session_status === "finished" ||
    stoppedReason === "finished"
  ) {
    status = "done";
  } else {
    status = "idle";
  }

  return { status, held, secretPending, questionPending, childTask };
}

export function isSubagentVisible(
  thread: SidebarThread,
  status: SubagentStatus,
  signals: SubagentRuntimeSignals,
): boolean {
  if (thread.archived_at) {
    return false;
  }
  if (!isSubagentThread(thread)) {
    return true;
  }
  if (signals.selectedThreadId === thread.id) {
    return true;
  }
  if (isActiveSubagentStatus(status)) {
    return true;
  }
  if (status === "failed") {
    return (
      !signals.dismissedFailedIds?.has(thread.id) &&
      isFreshSubagentFailure(thread, signals)
    );
  }
  return false;
}

/**
 * A failure is fresh when it happened in this browser session, or when the
 * server-dated failure falls inside SUBAGENT_FAILURE_ATTENTION_WINDOW_MS.
 * Older failures are history: they stay reachable (selecting the thread keeps
 * it visible) but no longer pin a red pill in the rail.
 */
function isFreshSubagentFailure(
  thread: SidebarThread,
  signals: SubagentRuntimeSignals,
): boolean {
  const tLive = signals.live[thread.id];
  if (
    tLive?.session?.status === "error" ||
    tLive?.stoppedReason === "error" ||
    tLive?.transcript?.stopped?.reason === "error"
  ) {
    return true;
  }
  const childTask = findChildTaskForThread(thread, signals.childTasks);
  const raw =
    thread.last_session_finished_at || childTask?.updated_at || thread.created_at;
  const ts = raw ? Date.parse(raw) : NaN;
  if (!Number.isFinite(ts)) {
    return false;
  }
  const now = signals.nowMs ?? Date.now();
  return now - ts <= SUBAGENT_FAILURE_ATTENTION_WINDOW_MS;
}

const MAX_LANE_PILL_LEN = 16;

function clampPill(label: string): string {
  if (label.length <= MAX_LANE_PILL_LEN) {
    return label;
  }
  return label.slice(0, MAX_LANE_PILL_LEN - 1) + "…";
}

export function formatLanePill(
  thread: SidebarThread,
  live?: SubagentLiveLike,
  childTask?: ChildTask,
): string | null {
  const role = (thread.squad_role || childTask?.squad_role || "").trim();
  if (role) {
    const clean = role.startsWith("local-") ? role.slice("local-".length) : role;
    return clean ? clampPill(clean) : null;
  }
  const model = (
    live?.session?.model ||
    thread.session?.model ||
    childTask?.model ||
    thread.last_session_model ||
    thread.model_override ||
    ""
  ).trim();
  if (!model) {
    return null;
  }
  const parts = model.split("/").filter(Boolean);
  const tail = parts.length > 0 ? parts[parts.length - 1] : model;
  return tail ? clampPill(tail) : null;
}

export function buildProjectSidebarTree(
  projectThreads: SidebarThread[],
  isProjectSelected: boolean,
  signals: SubagentRuntimeSignals,
): SidebarTreeNode[] {
  const unarchived = projectThreads.filter((t) => !t.archived_at);
  if (unarchived.length === 0) {
    return [];
  }

  const byId = new Map<string, SidebarThread>();
  for (const t of unarchived) {
    byId.set(t.id, t);
  }

  // Initial parent links within this project; cross-project or missing parents
  // fall back gracefully to top-level (null).
  const effectiveParent = new Map<string, string | null>();
  for (const t of unarchived) {
    const raw = parentLinkId(t);
    if (!raw || raw === t.id || !byId.has(raw)) {
      effectiveParent.set(t.id, null);
    } else {
      effectiveParent.set(t.id, raw);
    }
  }

  // Deterministic cycle guard: sever any back-edge so the graph is always a forest.
  for (const t of unarchived) {
    const visited = new Set<string>([t.id]);
    let cur = effectiveParent.get(t.id) ?? null;
    while (cur !== null) {
      if (visited.has(cur)) {
        // cur closes a cycle; promote cur to a root to break the cycle cleanly.
        effectiveParent.set(cur, null);
        break;
      }
      visited.add(cur);
      cur = effectiveParent.get(cur) ?? null;
    }
  }

  const childrenMap = new Map<string | null, SidebarThread[]>();
  for (const t of unarchived) {
    const p = effectiveParent.get(t.id) ?? null;
    const bucket = childrenMap.get(p);
    if (bucket) {
      bucket.push(t);
    } else {
      childrenMap.set(p, [t]);
    }
  }

  const buildNode = (
    t: SidebarThread,
    depth: number,
    path: Set<string>,
  ): SidebarTreeNode | null => {
    if (path.has(t.id)) {
      return null;
    }
    const nextPath = new Set(path);
    nextPath.add(t.id);

    const rawKids = childrenMap.get(t.id) ?? [];
    const visibleChildren: SidebarTreeNode[] = [];
    for (const kid of rawKids) {
      const built = buildNode(kid, depth + 1, nextPath);
      if (built) {
        visibleChildren.push(built);
      }
    }

    const { status, held, secretPending, questionPending, childTask } =
      resolveSubagentStatus(t, signals);
    const subagent = isSubagentThread(t);
    const selfVisible = isSubagentVisible(t, status, signals);

    // Keep an ancestor visible if any visible descendant lives beneath it
    // (e.g. a cross-project QB thread that is temporarily idle while workers run).
    if (!selfVisible && visibleChildren.length === 0) {
      return null;
    }

    let activeDescendantCount = 0;
    let anyHeld = held;
    let anySecret = secretPending;
    let anyQuestion = questionPending;
    let anyFailed = status === "failed";
    let selectedInSubtree =
      signals.selectedThreadId === t.id ||
      Boolean(
        signals.selectedThreadId &&
          (signals.childTasks[t.id] ?? []).some(
            (ct) => ct.child_thread_id === signals.selectedThreadId,
          ),
      );

    for (const kid of visibleChildren) {
      activeDescendantCount +=
        (isActiveSubagentStatus(kid.status) ? 1 : 0) +
        kid.activeDescendantCount;
      if (kid.anyHeld) anyHeld = true;
      if (kid.anySecret) anySecret = true;
      if (kid.anyQuestion) anyQuestion = true;
      if (kid.anyFailed) anyFailed = true;
      if (kid.selectedInSubtree) selectedInSubtree = true;
    }

    return {
      thread: t,
      depth,
      isSubagent: subagent,
      status,
      lanePill: formatLanePill(t, signals.live[t.id], childTask),
      held,
      secretPending,
      questionPending,
      children: visibleChildren,
      activeDescendantCount,
      anyHeld,
      anySecret,
      anyQuestion,
      anyFailed,
      selectedInSubtree,
    };
  };

  const roots: SidebarTreeNode[] = [];
  for (const rootThread of childrenMap.get(null) ?? []) {
    const built = buildNode(rootThread, 0, new Set());
    if (built) {
      roots.push(built);
    }
  }

  if (isProjectSelected) {
    return roots;
  }

  return roots.filter(
    (node) =>
      isActiveSubagentStatus(node.status) ||
      isThreadLive(signals.live, node.thread) ||
      node.activeDescendantCount > 0 ||
      node.anyHeld ||
      node.anySecret ||
      node.anyQuestion ||
      node.selectedInSubtree,
  );
}
