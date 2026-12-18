import { useCallback, useSyncExternalStore } from "react";
import type { DecisionRecord, PlanEntry, TurnReceipt } from "./api";
import type {
  DoneEvidence,
  PayloadDone,
  PayloadSessionStopped,
  ToolEvidence,
  WsEnvelope,
} from "./events";
import { applyHostExecEvent } from "./hostExecElevated";
import { emptyTranscript, type Transcript } from "./liveState";
import { isSessionWorking } from "./threadState";

export interface LiveSessionSummary {
  id: string;
  status: string;
  model: string;
  started_at?: string;
}

/**
 * Low-frequency per-thread lifecycle and approval state.
 * Only changes on session lifecycle frames, held-decision refreshes, or
 * stream reconnects — never on 60 Hz text/thought/tool streaming frames.
 */
export interface ThreadLiveStatus {
  session: LiveSessionSummary | null;
  held: boolean;
  heldHydrated?: boolean;
  heldRecords: DecisionRecord[];
  reconnected: boolean;
  hasRun: boolean;
  stoppedSessionId: string | null;
  stoppedReason?: PayloadSessionStopped["reason"] | null;
}

export const EMPTY_LIVE_STATUS: ThreadLiveStatus = Object.freeze({
  session: null,
  held: false,
  heldHydrated: false,
  heldRecords: [],
  reconnected: false,
  hasRun: false,
  stoppedSessionId: null,
  stoppedReason: null,
});

export const EMPTY_TRANSCRIPT: Transcript = Object.freeze(emptyTranscript(null));

const SESSION_SEQ_RE = /^s_(\d+)_/;

/**
 * Reports whether an incoming session frame belongs to an older session than
 * the thread's currently active live session (for example, historical
 * replayRing frames from Turn 1 replaying after snapshot(Turn 2)).
 */
export function isOlderSessionFrame(
  cur: LiveSessionSummary | null,
  incomingSessionId: string,
  incomingStartedAt?: string,
): boolean {
  if (!cur || !incomingSessionId || cur.id === incomingSessionId) {
    return false;
  }
  const curMatch = SESSION_SEQ_RE.exec(cur.id);
  const inMatch = SESSION_SEQ_RE.exec(incomingSessionId);
  if (curMatch && inMatch) {
    const curSeq = Number(curMatch[1]);
    const inSeq = Number(inMatch[1]);
    if (inSeq < curSeq) return true;
    if (inSeq > curSeq) return false;
  }
  if (incomingStartedAt && cur.started_at) {
    return incomingStartedAt <= cur.started_at;
  }
  return false;
}

/**
 * Returns true when a non-snapshot frame is a historical replayRing frame
 * (seq <= idleSnapshotSeq) for a thread whose idle snapshot (session: null)
 * already proves every session at or below that sequence has finished.
 *
 * When the server sends snapshot(seq=N, session: null) it then replays all
 * ring frames with seq <= N, including session_started/session_stopped pairs
 * from ALREADY-FINISHED sessions. Applying those resurrects a phantom
 * "running" session (and its subagent pulses / desktop notifications) even
 * though the durable transcript comes from REST /messages. Frames at or below
 * the idle snapshot's seq are therefore stale; any frame above it is live and
 * must apply normally. When a session IS running at snapshot time, no idle
 * seq is recorded, so replay of the running session's frames is untouched.
 */
export function isStaleIdleReplayFrame(
  idleSnapshotSeq: number,
  env: Pick<WsEnvelope, "kind" | "seq">,
): boolean {
  return (
    idleSnapshotSeq > 0 &&
    env.kind !== "snapshot" &&
    typeof env.seq === "number" &&
    env.seq > 0 &&
    env.seq <= idleSnapshotSeq
  );
}

function normalizeLiveSession(
  s: LiveSessionSummary | null,
): LiveSessionSummary | null {
  if (!s || !isSessionWorking(s)) return null;
  return {
    id: s.id,
    status: s.status,
    model: s.model,
    started_at: s.started_at,
  };
}

function sessionsEqual(
  a: LiveSessionSummary | null,
  b: LiveSessionSummary | null,
): boolean {
  if (a === b) return true;
  if (a === null || b === null) return false;
  return (
    a.id === b.id &&
    a.status === b.status &&
    a.model === b.model &&
    a.started_at === b.started_at
  );
}

function decisionsShallowEqual(
  a: DecisionRecord[],
  b: DecisionRecord[],
): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (
      a[i].id !== b[i].id ||
      a[i].status !== b[i].status ||
      a[i].verdict !== b[i].verdict ||
      a[i].outcome !== b[i].outcome
    ) {
      return false;
    }
  }
  return true;
}

/**
 * External store isolating high-frequency streaming transcript frames (60 Hz
 * text_delta/thought_delta, tool_start/tool_end, plan) from low-frequency
 * lifecycle/hold status consumed by App, the project rail, and ThreadView.
 */
export class LiveStore {
  private statusMap: Record<string, ThreadLiveStatus> = {};
  private transcriptMap = new Map<string, Transcript>();
  private statusListeners = new Set<() => void>();
  private threadStatusListeners = new Map<string, Set<() => void>>();
  private transcriptListeners = new Map<string, Set<() => void>>();
  // Stage F: frame-level observers (see subscribeFrames).
  private frameListeners = new Set<(tid: string, env: WsEnvelope) => void>();
  // WS replay hardening: per-thread seq of the last idle (session: null)
  // snapshot. Ring frames at or below it are historical replays of finished
  // sessions and must not resurrect running state. See isStaleIdleReplayFrame.
  private idleSnapshotSeqMap: Record<string, number> = {};

  // --- snapshots (referentially stable when unchanged) ----------------------

  getStatusMap = (): Record<string, ThreadLiveStatus> => this.statusMap;

  getThreadStatus = (tid: string): ThreadLiveStatus =>
    this.statusMap[tid] ?? EMPTY_LIVE_STATUS;

  getTranscript = (tid: string): Transcript =>
    this.transcriptMap.get(tid) ?? EMPTY_TRANSCRIPT;

  getSession(tid: string): LiveSessionSummary | null {
    return this.statusMap[tid]?.session ?? null;
  }

  isHeld(tid: string): boolean {
    return this.statusMap[tid]?.held === true;
  }

  /**
   * True when `env` is a historical replayRing frame for an idle thread (its
   * latest snapshot carried no working session): App checks this BEFORE
   * applyFrame so it never flips threads to "running", never fires the
   * "the session finished" desktop notification, and never emits spurious
   * hasActive pulses for already-finished subagents.
   */
  isStaleIdleReplay(tid: string, env: WsEnvelope): boolean {
    return isStaleIdleReplayFrame(this.idleSnapshotSeqMap[tid] ?? 0, env);
  }

  // --- subscriptions --------------------------------------------------------

  subscribeStatus = (listener: () => void): (() => void) => {
    this.statusListeners.add(listener);
    return () => {
      this.statusListeners.delete(listener);
    };
  };

  subscribeThreadStatus = (
    tid: string,
    listener: () => void,
  ): (() => void) => {
    let set = this.threadStatusListeners.get(tid);
    if (!set) {
      set = new Set();
      this.threadStatusListeners.set(tid, set);
    }
    set.add(listener);
    return () => {
      const cur = this.threadStatusListeners.get(tid);
      if (!cur) return;
      cur.delete(listener);
      if (cur.size === 0) this.threadStatusListeners.delete(tid);
    };
  };

  // Stage F: a frame-level observer channel. The transcript
  // subscriptions only expose merged transcript state; components
  // that must react to a specific frame kind (e.g. `turn.steered`
  // snapshots for chronological steer segmentation) subscribe here.
  // Observers fire only for frames the store actually applied.
  subscribeFrames = (
    listener: (tid: string, env: WsEnvelope) => void,
  ): (() => void) => {
    this.frameListeners.add(listener);
    return () => {
      this.frameListeners.delete(listener);
    };
  };

  subscribeTranscript = (
    tid: string,
    listener: () => void,
  ): (() => void) => {
    let set = this.transcriptListeners.get(tid);
    if (!set) {
      set = new Set();
      this.transcriptListeners.set(tid, set);
    }
    set.add(listener);
    return () => {
      const cur = this.transcriptListeners.get(tid);
      if (!cur) return;
      cur.delete(listener);
      if (cur.size === 0) this.transcriptListeners.delete(tid);
    };
  };

  private emitStatus(tids: string[]): void {
    for (const listener of this.statusListeners) {
      listener();
    }
    for (const tid of tids) {
      const perThread = this.threadStatusListeners.get(tid);
      if (perThread) {
        for (const listener of perThread) {
          listener();
        }
      }
    }
  }

  private emitTranscript(tid: string): void {
    const set = this.transcriptListeners.get(tid);
    if (!set) return;
    for (const listener of set) {
      listener();
    }
  }

  // --- mutations ------------------------------------------------------------

  seedSessions(
    threads: readonly { id: string; session: LiveSessionSummary | null }[],
  ): void {
    if (threads.length === 0) return;
    let nextMap: Record<string, ThreadLiveStatus> | null = null;
    const changedIds: string[] = [];
    for (const t of threads) {
      const cur = (nextMap ?? this.statusMap)[t.id] ?? EMPTY_LIVE_STATUS;
      const nextSession = normalizeLiveSession(t.session);
      if (sessionsEqual(cur.session, nextSession)) {
        continue;
      }
      if (nextMap === null) {
        nextMap = { ...this.statusMap };
      }
      nextMap[t.id] = {
        ...cur,
        session: nextSession,
      };
      changedIds.push(t.id);
    }
    if (nextMap !== null) {
      this.statusMap = nextMap;
      this.emitStatus(changedIds);
    }
  }

  setHeldDecisions(tid: string, decisions: DecisionRecord[]): void {
    const hasPending = decisions.some((r) => r.status === "pending");
    const curStatus = this.statusMap[tid] ?? EMPTY_LIVE_STATUS;
    const statusChanged =
      curStatus.held !== hasPending ||
      curStatus.heldHydrated !== true ||
      !decisionsShallowEqual(curStatus.heldRecords, decisions);

    if (statusChanged) {
      this.statusMap = {
        ...this.statusMap,
        [tid]: {
          ...curStatus,
          held: hasPending,
          heldHydrated: true,
          heldRecords: decisions,
        },
      };
    }

    const curTr = this.transcriptMap.get(tid) ?? emptyTranscript(null);
    const trChanged = !decisionsShallowEqual(curTr.held, decisions);
    if (trChanged) {
      this.transcriptMap.set(tid, { ...curTr, held: decisions });
    }

    if (statusChanged) {
      this.emitStatus([tid]);
    }
    if (trChanged) {
      this.emitTranscript(tid);
    }
  }

  markReconnected(tid: string): void {
    const curStatus = this.statusMap[tid] ?? EMPTY_LIVE_STATUS;
    if (curStatus.reconnected) return;
    this.statusMap = {
      ...this.statusMap,
      [tid]: { ...curStatus, reconnected: true },
    };
    this.emitStatus([tid]);
  }

  appendDeltas(
    entries: Iterable<[string, { text: string; thought: string }]>,
  ): void {
    const touched = new Set<string>();
    for (const [tid, chunk] of entries) {
      if (chunk.text === "" && chunk.thought === "") continue;
      const curTr = this.transcriptMap.get(tid) ?? emptyTranscript(null);
      this.transcriptMap.set(tid, {
        ...curTr,
        text: curTr.text + chunk.text,
        thought: curTr.thought + chunk.thought,
      });
      touched.add(tid);
    }
    for (const tid of touched) {
      this.emitTranscript(tid);
    }
  }

  applyFrame(tid: string, env: WsEnvelope): void {
    // Historical replay of an idle thread's finished sessions: ignore it
    // entirely (no phantom "running", no hasRun flip, no transcript mutation).
    if (isStaleIdleReplayFrame(this.idleSnapshotSeqMap[tid] ?? 0, env)) {
      return;
    }
    const curStatus = this.statusMap[tid] ?? EMPTY_LIVE_STATUS;
    const curTr = this.transcriptMap.get(tid) ?? emptyTranscript(null);

    if (
      env.kind !== "snapshot" &&
      env.kind !== "session_started" &&
      env.kind !== "session_stopped" &&
      curStatus.session !== null &&
      env.session_id &&
      env.session_id !== curStatus.session.id &&
      isOlderSessionFrame(curStatus.session, env.session_id, env.ts)
    ) {
      return;
    }

    let nextStatus: ThreadLiveStatus | null = null;
    let nextTr: Transcript | null = null;

    switch (env.kind) {
      case "snapshot": {
        const s = (
          env.payload as {
            session: LiveSessionSummary | null;
          }
        ).session;
        const nextSession: LiveSessionSummary | null =
          s === null || !isSessionWorking(s)
            ? null
            : {
                id: s.id,
                status: s.status,
                model: s.model,
                started_at: s.started_at ?? curStatus.session?.started_at,
              };
        if (!sessionsEqual(curStatus.session, nextSession)) {
          nextStatus = { ...curStatus, session: nextSession };
        }
        // Track the idle snapshot's seq so historical replayRing frames at or
        // below it are ignored (isStaleIdleReplayFrame); a snapshot carrying a
        // working session clears any prior idle marker.
        const snapSeq = typeof env.seq === "number" ? env.seq : 0;
        if (nextSession === null) {
          if (snapSeq > 0) {
            this.idleSnapshotSeqMap[tid] = snapSeq;
          }
        } else {
          delete this.idleSnapshotSeqMap[tid];
        }
        break;
      }
      case "session_started": {
        const p = env.payload as {
          session_id: string;
          model: string;
          started_at?: string;
        };
        if (isOlderSessionFrame(curStatus.session, p.session_id, p.started_at || env.ts)) {
          return;
        }
        // A live session started above the idle snapshot marker invalidates
        // the marker: subsequent frames of this session must apply normally.
        if (
          typeof env.seq === "number" &&
          env.seq > (this.idleSnapshotSeqMap[tid] ?? 0)
        ) {
          delete this.idleSnapshotSeqMap[tid];
        }
        const nextSession: LiveSessionSummary = {
          id: p.session_id,
          status: "running",
          model: p.model,
          started_at: p.started_at || env.ts || new Date().toISOString(),
        };
        nextStatus = {
          ...curStatus,
          session: nextSession,
          heldRecords: [],
          reconnected: false,
          hasRun: true,
          stoppedSessionId: null,
          stoppedReason: null,
        };
        nextTr = emptyTranscript(p.model);
        break;
      }
      case "turn.steered":
        break;
      case "text_delta": {
        const delta = (env.payload as { delta: string }).delta;
        if (delta !== "") {
          nextTr = { ...curTr, text: curTr.text + delta };
        }
        break;
      }
      case "thought_delta": {
        const delta = (env.payload as { delta: string }).delta;
        if (delta !== "") {
          nextTr = { ...curTr, thought: curTr.thought + delta };
        }
        break;
      }
      case "plan": {
        const entries = (
          (env.payload as { entries?: PlanEntry[] }).entries ?? []
        ).map((e) => ({
          content: e.content,
          status: e.status,
        }));
        nextTr = { ...curTr, plan: entries };
        break;
      }
      case "tool_start": {
        const p = env.payload as {
          call_id: string;
          tool: string;
          args_excerpt: string;
          decision_id?: string;
          auto_review?: Record<string, unknown>;
        };
        nextTr = {
          ...curTr,
          tools: [
            ...curTr.tools,
            {
              call_id: p.call_id,
              tool: p.tool,
              args_excerpt: p.args_excerpt,
              ...(p.decision_id ? { decision_id: p.decision_id } : {}),
              ...(p.auto_review &&
              typeof p.auto_review === "object" &&
              !Array.isArray(p.auto_review)
                ? { auto_review: p.auto_review }
                : {}),
            },
          ],
        };
        break;
      }
      case "tool_end": {
        const p = env.payload as {
          call_id: string;
          ok: boolean;
          result_excerpt?: string;
          duration_ms: number;
          evidence: ToolEvidence;
          unrouted?: boolean;
          auto_review?: Record<string, unknown>;
        };
        const pAutoReview =
          p.auto_review &&
          typeof p.auto_review === "object" &&
          !Array.isArray(p.auto_review)
            ? p.auto_review
            : undefined;
        nextTr = {
          ...curTr,
          tools: curTr.tools.map((t) =>
            t.call_id === p.call_id
              ? {
                  ...t,
                  unrouted: t.unrouted === true || p.unrouted === true,
                  ...(t.auto_review === undefined && pAutoReview !== undefined
                    ? { auto_review: pAutoReview }
                    : {}),
                  end: {
                    ok: p.ok,
                    duration_ms: p.duration_ms,
                    ...(typeof p.result_excerpt === "string" &&
                    p.result_excerpt !== ""
                      ? { result_excerpt: p.result_excerpt }
                      : {}),
                    evidence: p.evidence,
                    ...(p.unrouted === true ? { unrouted: true } : {}),
                    ...(pAutoReview !== undefined
                      ? { auto_review: pAutoReview }
                      : {}),
                  },
                }
              : t,
          ),
        };
        break;
      }
      case "unrouted_effect": {
        const p = env.payload as { call_id: string };
        nextTr = {
          ...curTr,
          tools: curTr.tools.map((t) =>
            t.call_id === p.call_id ? { ...t, unrouted: true } : t,
          ),
        };
        break;
      }
      case "policy_denied": {
        const p = env.payload as {
          call_id: string;
          tool: string;
          rule: string;
          reason: string;
        };
        nextTr = {
          ...curTr,
          tools: [
            ...curTr.tools,
            {
              call_id: p.call_id,
              tool: p.tool,
              args_excerpt: "",
              denied: p.reason,
            },
          ],
        };
        break;
      }
      case "held_step": {
        if (!curStatus.held || curStatus.heldHydrated !== true) {
          nextStatus = { ...curStatus, held: true, heldHydrated: true };
        }
        break;
      }
      case "host_exec.elevated.awaiting_confirmation":
      case "host_exec.completed":
      case "host_exec.elevated.rejected":
      case "host_exec.elevated.expired":
      case "host_exec.elevated.cancelled":
      case "host_exec.elevated.refused":
      case "host_exec.elevated.failed":
      case "host_exec.elevated_unavailable": {
        const updatedTools = applyHostExecEvent(
          curTr.tools,
          env.kind,
          env.payload,
        );
        if (updatedTools !== curTr.tools) {
          nextTr = { ...curTr, tools: updatedTools };
        }
        break;
      }
      case "done": {
        const donePayload = env.payload as PayloadDone & { evidence: DoneEvidence };
        nextTr = {
          ...curTr,
          done: donePayload,
          ...(donePayload.receipt ? { receipt: donePayload.receipt } : {}),
        };
        break;
      }
      case "turn_receipt": {
        const receipt = env.payload as TurnReceipt | null;
        if (receipt && typeof receipt === "object") {
          nextTr = { ...curTr, receipt };
        }
        break;
      }
      case "session_stopped": {
        const p = env.payload as PayloadSessionStopped;
        if (curStatus.session !== null && curStatus.session.id !== p.session_id) {
          return;
        }
        nextTr = { ...curTr, stopped: p };
        nextStatus = {
          ...curStatus,
          session: null,
          stoppedSessionId: p.session_id,
          stoppedReason: p.reason,
        };
        break;
      }
    }

    if (nextStatus !== null) {
      this.statusMap = { ...this.statusMap, [tid]: nextStatus };
    }
    if (nextTr !== null) {
      this.transcriptMap.set(tid, nextTr);
    }

    if (nextStatus !== null) {
      this.emitStatus([tid]);
    }
    if (nextTr !== null) {
      this.emitTranscript(tid);
    }

    // Stage F: the frame was accepted; let frame-level observers see it.
    for (const listener of this.frameListeners) {
      listener(tid, env);
    }
  }

  retireSession(tid: string, stoppedId: string): void {
    const curStatus = this.statusMap[tid] ?? EMPTY_LIVE_STATUS;
    if (curStatus.session !== null && curStatus.session.id !== stoppedId) {
      return;
    }
    if (
      curStatus.stoppedSessionId !== null &&
      curStatus.stoppedSessionId !== stoppedId
    ) {
      return;
    }
    const curTr = this.transcriptMap.get(tid) ?? emptyTranscript(null);
    this.statusMap = {
      ...this.statusMap,
      [tid]: {
        ...curStatus,
        session: null,
        reconnected: false,
        hasRun: false,
        stoppedSessionId: null,
        stoppedReason: null,
      },
    };
    this.transcriptMap.set(tid, emptyTranscript(curTr.model));
    this.emitStatus([tid]);
    this.emitTranscript(tid);
  }

  /**
   * Reconciles a stale session after Stop returns 409 ("is already terminal" /
   * "is not running"): clears `session` to null for every thread holding
   * `sessionId` and returns the affected thread IDs.
   */
  clearSessionById(sessionId: string): string[] {
    if (!sessionId) return [];
    let nextMap: Record<string, ThreadLiveStatus> | null = null;
    const changedIds: string[] = [];
    for (const [tid, cur] of Object.entries(this.statusMap)) {
      if (cur.session?.id !== sessionId) continue;
      if (nextMap === null) {
        nextMap = { ...this.statusMap };
      }
      nextMap[tid] = {
        ...cur,
        session: null,
        stoppedSessionId: sessionId,
      };
      changedIds.push(tid);
    }
    if (nextMap !== null) {
      this.statusMap = nextMap;
      this.emitStatus(changedIds);
    }
    return changedIds;
  }

  clearThread(tid: string): void {
    let statusChanged = false;
    if (tid in this.statusMap) {
      const next = { ...this.statusMap };
      delete next[tid];
      this.statusMap = next;
      statusChanged = true;
    }
    delete this.idleSnapshotSeqMap[tid];
    const trChanged = this.transcriptMap.delete(tid);
    if (statusChanged) {
      this.emitStatus([tid]);
    }
    if (trChanged) {
      this.emitTranscript(tid);
    }
  }
}

export const liveStore = new LiveStore();

const NOOP_UNSUBSCRIBE = () => {};

export function useAllLiveStatus(
  store: LiveStore = liveStore,
): Record<string, ThreadLiveStatus> {
  return useSyncExternalStore(
    store.subscribeStatus,
    store.getStatusMap,
    store.getStatusMap,
  );
}

export function useThreadLiveStatus(
  threadId: string | null,
  store: LiveStore = liveStore,
): ThreadLiveStatus {
  const subscribe = useCallback(
    (listener: () => void) =>
      threadId ? store.subscribeThreadStatus(threadId, listener) : NOOP_UNSUBSCRIBE,
    [store, threadId],
  );
  const getSnapshot = useCallback(
    () => (threadId ? store.getThreadStatus(threadId) : EMPTY_LIVE_STATUS),
    [store, threadId],
  );
  return useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
}

export function useThreadTranscript(
  threadId: string | null,
  store: LiveStore = liveStore,
): Transcript {
  const subscribe = useCallback(
    (listener: () => void) =>
      threadId ? store.subscribeTranscript(threadId, listener) : NOOP_UNSUBSCRIBE,
    [store, threadId],
  );
  const getSnapshot = useCallback(
    () => (threadId ? store.getTranscript(threadId) : EMPTY_TRANSCRIPT),
    [store, threadId],
  );
  return useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
}
