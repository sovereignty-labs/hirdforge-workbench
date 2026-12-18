// Per-thread WS event stream client (contract: docs/specs/WORKBENCH_SERVER_API_v1.md,
// "WebSocket — thread-scoped event stream"). Server→client only; control is REST.
// Reconnect semantics — no silent holes (O16, Phase 6 Task 6.3): every
// envelope carries a monotonic per-thread `seq`; every (re)connect gets a
// `snapshot` frame first, and a redial with `?last_seq=N` gets the server's
// ring frames after N replayed before the live stream resumes. When the ring
// has rolled past the gap the snapshot carries `replay_truncated` and the
// view renders the marker — the degrade is surfaced, bounded and explicit
// instead of always-on. A seq that goes backwards is a new epoch (server
// restart / ring drop): the snapshot's flag already surfaced the hole, so
// tracking resets.

import {
  api,
  ApiError,
  desktopToken,
  type HostExecAwaitingConfirmationPayload,
  type HostExecCompletedPayload,
  type HostExecElevatedTerminalPayload,
  type SessionSummary,
  type Thread,
  type TurnReceipt,
} from "./api";

export type {
  HostExecAwaitingConfirmationPayload,
  HostExecCompletedPayload,
  HostExecElevatedTerminalPayload,
};

export interface WsEnvelope {
  ts: string;
  thread_id: string;
  session_id: string | null;
  seq: number;
  kind: string;
  payload: unknown;
}

export interface PayloadSnapshot {
  thread: Thread;
  session: SessionSummary | null;
  /** O16: the reconnect gap rolled past the replay ring — the transcript hole is real. */
  replay_truncated?: boolean;
}

export interface PayloadSessionStarted {
  session_id: string;
  model: string;
}

export interface PayloadTextDelta {
  delta: string;
}

export interface PayloadToolStart {
  call_id: string;
  tool: string;
  args_excerpt: string;
  started_at: string;
  // Auto-review metadata (Wave 2B): calm chip on the tool line when present.
  auto_review?: Record<string, unknown>;
}

export interface ToolEvidence {
  summary: string;
  command?: string;
  path?: string;
}

export interface PayloadToolEnd {
  call_id: string;
  tool: string;
  ok: boolean;
  result_excerpt: string;
  duration_ms: number;
  evidence: ToolEvidence;
  // Auto-review metadata (Wave 2B): carried through to the tool line's end.
  auto_review?: Record<string, unknown>;
}

export interface PayloadHeldStep {
  call_id: string;
  tool: string;
  verdict: string;
  reason: string;
  // Auto-review metadata (Wave 2B): present when the hold was auto-reviewed.
  auto_review?: Record<string, unknown>;
}

export interface DoneEvidence {
  diff_ref: string;
  tool_calls: number;
  duration_ms: number;
}

export interface PayloadDone {
  ok: boolean;
  content: string;
  error?: string;
  evidence: DoneEvidence;
  receipt?: TurnReceipt | null;
}

export interface PayloadSessionStopped {
  session_id: string;
  reason: "finished" | "stopped_by_operator" | "stopped_by_server_shutdown" | "error";
}

export interface ThreadStreamHandlers {
  onFrame: (env: WsEnvelope) => void;
  /** Raised when a reconnect's snapshot reports replay_truncated (O16): the transcript hole is real. */
  onReplayTruncated?: () => void;
  /** Raised when the socket closes and will not be redialed (stopped=true) or failed hard. */
  onClosed?: () => void;
  /** Raised when the underlying WebSocket transitions between open and closed. */
  onStatusChange?: (connected: boolean) => void;
}

export interface ThreadStream {
  /** Stop and close; no further redials. */
  close: () => void;
}

/**
 * Safe upper bound on simultaneous per-thread /events WebSockets opened by one
 * renderer. Chromium / Electron enforces a hard 255-WebSocket limit per
 * renderer process (ERR_INSUFFICIENT_RESOURCES); staying well below it ensures
 * active and selected threads can never be starved by hundreds of old idle
 * threads in a large project.
 */
export const MAX_LIVE_STREAMS = 64;

export interface LiveStreamSelectionInput {
  /** Selected thread, its subagent family, tiled threads, active chat, staged Tomtes. */
  priorityIds: Iterable<string>;
  /** Any thread across all projects that is running, held, or an active subagent. */
  liveIds: Iterable<string>;
  /** Non-archived threads in the selected project, newest-first. */
  selectedProjectIds: Iterable<string>;
  /** Optional cap override (defaults to MAX_LIVE_STREAMS). */
  maxStreams?: number;
}

/**
 * Selects the bounded set of thread IDs that should maintain open /events
 * WebSockets. Priority and live/active threads are always included; remaining
 * capacity up to `maxStreams` is filled newest-first from the selected project.
 */
export function selectLiveStreamThreadIds(
  input: LiveStreamSelectionInput,
): string[] {
  const cap = Math.max(1, input.maxStreams ?? MAX_LIVE_STREAMS);
  const chosen = new Set<string>();
  for (const id of input.priorityIds) {
    if (id) chosen.add(id);
  }
  for (const id of input.liveIds) {
    if (id) chosen.add(id);
  }
  for (const id of input.selectedProjectIds) {
    if (chosen.size >= cap) break;
    if (id) chosen.add(id);
  }
  return Array.from(chosen).sort();
}

export interface ActiveThreadStreamInput {
  mode: "projects" | "chat" | "design" | "tomte";
  isTiledMode: boolean;
  selectedThread: string | null;
  selectedChatId: string | null;
  selectedTomteId: string | null;
  autotileTileIds: readonly string[];
  tomteStageIds: readonly string[];
  threadsByProject: Readonly<
    Record<
      string,
      readonly {
        id: string;
        archived_at?: string | null;
        parent_thread_id?: string | null;
        launched_by_thread_id?: string | null;
        subagent_status?: string;
        pending_question_count?: number;
        pending_decision_count?: number;
      }[]
    >
  >;
  chats: readonly {
    id: string;
    archived_at?: string | null;
    session?: { status?: string } | null;
  }[];
  tomtes: readonly {
    id: string;
    thread_id?: string | null;
    mood?: string;
    pending_holds?: number;
    pending_questions?: number;
    active_loop?: unknown;
  }[];
  isLiveThread: (thread: { id: string }) => boolean;
  isLiveSession: (session: { status?: string } | null | undefined) => boolean;
  isActiveSubagent: (status: string) => boolean;
}

/**
 * Computes the sorted list of thread IDs that need per-thread `/events` WS
 * connections. Only selected/tiled/active-mode threads and truly live threads
 * are included — idle background threads in the project sidebar do NOT open
 * idle per-thread WebSockets.
 */
export function computeActiveThreadStreamIds(
  input: ActiveThreadStreamInput,
): string[] {
  const priorityIds = new Set<string>();
  const liveIds = new Set<string>();

  for (const list of Object.values(input.threadsByProject)) {
    for (const t of list) {
      if (t.archived_at) continue;
      if (
        input.isLiveThread(t) ||
        (t.subagent_status !== undefined &&
          input.isActiveSubagent(t.subagent_status)) ||
        (t.pending_question_count ?? 0) > 0 ||
        (t.pending_decision_count ?? 0) > 0
      ) {
        liveIds.add(t.id);
      }
    }
  }
  for (const c of input.chats) {
    if (c.archived_at) continue;
    if (input.isLiveSession(c.session) || input.isLiveThread(c)) {
      liveIds.add(c.id);
    }
  }
  for (const tm of input.tomtes) {
    if (!tm.thread_id) continue;
    if (
      tm.mood === "working" ||
      (tm.pending_holds ?? 0) > 0 ||
      (tm.pending_questions ?? 0) > 0 ||
      Boolean(tm.active_loop)
    ) {
      liveIds.add(tm.thread_id);
    }
  }

  if (
    input.selectedThread &&
    (input.mode === "projects" || input.mode === "design")
  ) {
    priorityIds.add(input.selectedThread);
    // Keep direct child / launched sub-agent threads of the selected thread
    // subscribed so follow-up turns on completed sub-agents immediately update
    // the parent's working badge and promote the row out of Archive.
    for (const list of Object.values(input.threadsByProject)) {
      for (const t of list) {
        if (t.archived_at) continue;
        if (
          t.parent_thread_id === input.selectedThread ||
          t.launched_by_thread_id === input.selectedThread
        ) {
          priorityIds.add(t.id);
        }
      }
    }
  }
  if (input.mode === "chat" && input.selectedChatId) {
    priorityIds.add(input.selectedChatId);
  }
  if (input.isTiledMode) {
    for (const tid of input.autotileTileIds) {
      priorityIds.add(tid);
    }
  }
  if (input.mode === "tomte") {
    const selTomte = input.selectedTomteId
      ? input.tomtes.find((t) => t.id === input.selectedTomteId)
      : undefined;
    if (selTomte?.thread_id) {
      priorityIds.add(selTomte.thread_id);
    }
    for (const sid of input.tomteStageIds) {
      const st = input.tomtes.find((t) => t.id === sid);
      if (st?.thread_id) {
        priorityIds.add(st.thread_id);
      }
    }
  }

  return selectLiveStreamThreadIds({
    priorityIds,
    liveIds,
    selectedProjectIds: [],
  });
}

/**
 * Returns true when the 15s `/api/v1/tomtes` fallback poller should be active:
 * only when signed in AND either viewing Tomtes mode or lacking an open
 * `/events` WebSocket.
 */
export function shouldPollTomtes(
  signedOut: boolean,
  mode: "projects" | "chat" | "design" | "tomte",
  wsConnected: boolean,
): boolean {
  if (signedOut) return false;
  return mode === "tomte" || !wsConnected;
}

/**
 * Reports whether an error from `api.stopSession` indicates the session is
 * already terminal or no longer running (HTTP 409 conflict), so the UI can
 * reconcile stale `working` badges instead of leaving them stuck.
 */
export function isAlreadyTerminalStopError(err: unknown): boolean {
  if (!(err instanceof ApiError)) return false;
  if (err.code !== "conflict") return false;
  return /already terminal|not running|reached its terminal/i.test(err.message);
}

// Desktop WS auth resilience: Electron injects Authorization on WS upgrades via
// webRequest, while plain browsers use the HttpOnly wb_session cookie set by
// POST /api/v1/session. If a Desktop WS handshake closes before opening (e.g.
// 401 after a profile switch or webRequest mismatch), bootstrap the same
// HttpOnly wb_session cookie once (deduplicated + throttled) so subsequent
// redials succeed immediately. No-op in plain browsers (desktopToken() -> null).
const DESKTOP_WS_BOOTSTRAP_COOLDOWN_MS = 10_000;
let desktopWsBootstrapAt = 0;
let desktopWsBootstrapInFlight: Promise<void> | null = null;

async function ensureDesktopWsSession(): Promise<void> {
  const now = Date.now();
  if (now - desktopWsBootstrapAt < DESKTOP_WS_BOOTSTRAP_COOLDOWN_MS) {
    return desktopWsBootstrapInFlight ?? undefined;
  }
  if (desktopWsBootstrapInFlight) {
    return desktopWsBootstrapInFlight;
  }
  desktopWsBootstrapAt = now;
  desktopWsBootstrapInFlight = (async () => {
    try {
      const tok = await desktopToken();
      if (tok) {
        await api.signIn(tok);
      }
    } catch {
      // Best-effort: normal reconnect backoff still applies if sign-in fails.
    } finally {
      desktopWsBootstrapInFlight = null;
    }
  })();
  return desktopWsBootstrapInFlight;
}

export function resetDesktopWsSessionBootstrapForTests(): void {
  desktopWsBootstrapAt = 0;
  desktopWsBootstrapInFlight = null;
}

function wsUrl(threadId: string, lastSeq: number): string {
  const proto = location.protocol === "https:" ? "wss" : "ws";
  const base = `${proto}://${location.host}/api/v1/threads/${threadId}/events`;
  return lastSeq > 0 ? `${base}?last_seq=${lastSeq}` : base;
}

// One socket per open thread (contract). connect() dials, receives the
// snapshot-first stream (plus the O16 replay batch), and redials with a
// short backoff until close() — a dead loopback server must not wedge the
// thread view.
export function openThreadEvents(
  threadId: string,
  handlers: ThreadStreamHandlers,
): ThreadStream {
  let stopped = false;
  let ws: WebSocket | null = null;
  let connected = false;
  let attempt = 0;
  let timer: ReturnType<typeof setTimeout> | null = null;
  // O16: the last-seen per-thread sequence, sent on every redial.
  let lastSeq = 0;

  const setConnected = (next: boolean): void => {
    if (connected === next) return;
    connected = next;
    handlers.onStatusChange?.(next);
  };

  const connect = (): void => {
    if (stopped) {
      return;
    }
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
    let opened = false;
    const sock = new WebSocket(wsUrl(threadId, lastSeq));
    ws = sock;
    sock.onopen = () => {
      opened = true;
      attempt = 0;
      setConnected(true);
    };
    sock.onmessage = (ev) => {
      let env: WsEnvelope;
      try {
        env = JSON.parse(String(ev.data)) as WsEnvelope;
      } catch {
        return; // a malformed frame is dropped, never fatal
      }
      if (env.thread_id !== threadId) {
        return;
      }
      // A seq below the last-seen one is a new epoch (server restart /
      // ring drop): the snapshot's replay_truncated already surfaced the
      // hole, so tracking resets before this frame is recorded.
      if (env.seq < lastSeq) {
        lastSeq = 0;
      }
      if (env.seq > lastSeq) {
        lastSeq = env.seq;
      }
      if (env.kind === "snapshot") {
        const snap = env.payload as PayloadSnapshot;
        if (snap.replay_truncated) {
          handlers.onReplayTruncated?.();
        }
      }
      handlers.onFrame(env);
    };
    sock.onclose = () => {
      if (ws === sock) {
        setConnected(false);
      }
      if (stopped || ws !== sock) {
        return;
      }
      if (!opened) {
        void ensureDesktopWsSession();
      }
      const delay = Math.min(4000, 500 * 2 ** Math.min(attempt, 4));
      attempt += 1;
      timer = setTimeout(() => {
        timer = null;
        connect();
      }, delay);
    };
  };

  // Wake immediately when the browser regains network connectivity or the tab
  // returns to the foreground instead of waiting out a backoff timer.
  const wakeReconnect = (): void => {
    if (stopped) return;
    const closed =
      ws === null ||
      ws.readyState === WebSocket.CLOSED ||
      ws.readyState === WebSocket.CLOSING;
    if (timer !== null || closed) {
      if (timer !== null) {
        clearTimeout(timer);
        timer = null;
      }
      attempt = 0;
      connect();
    }
  };
  const onVisibilityChange = (): void => {
    if (
      typeof document !== "undefined" &&
      document.visibilityState === "visible"
    ) {
      wakeReconnect();
    }
  };
  if (typeof window !== "undefined" && typeof window.addEventListener === "function") {
    window.addEventListener("online", wakeReconnect);
  }
  if (
    typeof document !== "undefined" &&
    typeof document.addEventListener === "function"
  ) {
    document.addEventListener("visibilitychange", onVisibilityChange);
  }

  connect();

  return {
    close: () => {
      stopped = true;
      if (timer !== null) {
        clearTimeout(timer);
        timer = null;
      }
      if (
        typeof window !== "undefined" &&
        typeof window.removeEventListener === "function"
      ) {
        window.removeEventListener("online", wakeReconnect);
      }
      if (
        typeof document !== "undefined" &&
        typeof document.removeEventListener === "function"
      ) {
        document.removeEventListener("visibilitychange", onVisibilityChange);
      }
      ws?.close();
      setConnected(false);
      handlers.onClosed?.();
    },
  };
}
