// RailBuiltinWidgets — 4 bounded, high-signal companion widgets for the
// Right-Hand Pop-Out Sidebar (Track U2):
//   1. Live Radar: active/running/waiting threads & subagents (max 6 rows,
//      collapses to a 1-line "All quiet" pill when idle)
//   2. Open PRs & CI: open/watched PRs with green/amber/red CI badge & 1-click jump
//   3. Compact Voice Dock: live STT/TTS engine + latency pill + voice selector +
//      quick Test Speaker button
//   4. Next Up: active loops + next max 3 scheduled/Tomte runs with countdown

import { useEffect, useMemo, useRef, useState } from "react";
import {
  safeHttpUrl,
  type ScheduledTask,
  type SecretRequest,
  type Thread,
  type ThreadPullRequest,
  type ThreadPullsResponse,
  type UserQuestion,
} from "./api";
import { loopsApi, type LoopRun } from "./loopsApi";
import { threadDisplayTitle } from "./appShared";
import type { ThreadLiveStatus } from "./liveStore";
import type { TomteRecord } from "./modesApi";
import { isThreadWorking } from "./threadState";
import { fetchVoiceStatus, type VoiceOption } from "./voiceApi";
import { VoicePlaybackController, loadVoiceSpeed, saveVoiceSpeed } from "./voiceClient";
import { useVoiceStatus } from "./VoiceContext";

export const RADAR_MAX_ROWS = 6;
export const PRS_MAX_ROWS = 6;
export const NEXT_UP_MAX_RUNS = 3;

// -----------------------------------------------------------------------------
// 1. Live Radar
// -----------------------------------------------------------------------------

export interface LiveRadarItem {
  id: string;
  kind: "thread" | "subagent" | "tomte";
  title: string;
  status: "held" | "waiting" | "running" | "queued";
  subtitle?: string;
  threadId?: string;
  tomteId?: string;
}

const RADAR_PRIORITY: Record<LiveRadarItem["status"], number> = {
  held: 0,
  waiting: 1,
  running: 2,
  queued: 3,
};

export function collectLiveRadarItems(params: {
  threads: Record<string, Thread[]>;
  live: Record<string, ThreadLiveStatus | undefined>;
  tomtes?: TomteRecord[];
  userQuestions?: Record<string, UserQuestion[] | undefined>;
  secretReqs?: Record<string, SecretRequest[] | undefined>;
}): { visible: LiveRadarItem[]; overflowCount: number; totalCount: number } {
  const items: LiveRadarItem[] = [];
  const seenThreadIds = new Set<string>();
  const tomteThreadIds = new Set<string>();
  for (const tm of params.tomtes ?? []) {
    const tid = tm.thread_id?.trim();
    if (tid) tomteThreadIds.add(tid);
  }

  for (const list of Object.values(params.threads)) {
    for (const t of list) {
      if (t.archived_at) continue;
      // Strict Tomte isolation (PR B): a Tomte thread that is NOT in the tomtes
      // roster (not loaded yet) has no Tomtes-mode target to route to, so it
      // is skipped entirely rather than opened as a raw Projects thread.
      if (t.kind === "tomte" || t.kind === "chat" || tomteThreadIds.has(t.id))
        continue;
      const liveSt = params.live[t.id];
      const hasHeld =
        Boolean(liveSt?.held) || (t.pending_decision_count ?? 0) > 0;
      const hasQuestion =
        Boolean(
          params.userQuestions?.[t.id]?.some((q) => q.status === "pending"),
        ) || (t.pending_question_count ?? 0) > 0;
      const hasSecret =
        Boolean(
          params.secretReqs?.[t.id]?.some((s) => s.status === "pending"),
        ) || (t.pending_secret_count ?? 0) > 0;
      const working = isThreadWorking(params.live, t);
      const subSt = t.subagent_status;
      const isSub = Boolean(
        t.is_subagent || t.parent_thread_id || t.launched_by_thread_id,
      );

      let status: LiveRadarItem["status"] | null = null;
      if (hasHeld || subSt === "held") status = "held";
      else if (hasQuestion || hasSecret || subSt === "waiting")
        status = "waiting";
      else if (working || subSt === "running") status = "running";
      else if (subSt === "queued") status = "queued";

      if (!status) continue;
      seenThreadIds.add(t.id);
      // Tomte subagents route through the owning Tomte, never a raw thread.
      const owningTomteId = (params.tomtes ?? []).find(
        (tm) =>
          (tm.thread_id && tm.thread_id === t.id) ||
          (t.parent_thread_id && t.parent_thread_id === tm.thread_id) ||
          (t.launched_by_thread_id &&
            t.launched_by_thread_id === tm.thread_id),
      )?.id;
      if (owningTomteId) {
        items.push({
          id: t.id,
          kind: "tomte",
          title:
            (params.tomtes ?? []).find((tm) => tm.id === owningTomteId)?.name ??
            threadDisplayTitle(t),
          status,
          subtitle: t.squad_role || t.model_override || undefined,
          threadId: t.id,
          tomteId: owningTomteId,
        });
        continue;
      }
      items.push({
        id: t.id,
        kind: isSub ? "subagent" : "thread",
        title: threadDisplayTitle(t),
        status,
        subtitle: t.squad_role || t.model_override || undefined,
        threadId: t.id,
      });
    }
  }

  for (const tomte of params.tomtes ?? []) {
    // Strict Tomte isolation (PR B): Tomte items ALWAYS carry tomteId so the
    // click routes through onSelectTomte — never as a raw Projects thread.
    if (!tomte.id) continue;
    const needs =
      tomte.mood === "needs_you" ||
      tomte.pending_holds > 0 ||
      tomte.pending_questions > 0;
    const working = tomte.mood === "working";
    if (!needs && !working) continue;
    items.push({
      id: tomte.id,
      kind: "tomte",
      title: tomte.name,
      status: tomte.pending_holds > 0 ? "held" : needs ? "waiting" : "running",
      subtitle: tomte.role || undefined,
      tomteId: tomte.id,
      // threadId intentionally unset: the click must route via tomteId, never
      // open the raw Tomte thread in Projects mode.
    });
  }

  items.sort((a, b) => RADAR_PRIORITY[a.status] - RADAR_PRIORITY[b.status]);

  return {
    visible: items.slice(0, RADAR_MAX_ROWS),
    overflowCount: Math.max(0, items.length - RADAR_MAX_ROWS),
    totalCount: items.length,
  };
}

export function LiveRadarWidget({
  threads,
  live,
  tomtes,
  userQuestions,
  secretReqs,
  onSelectThread,
  onSelectTomte,
}: {
  threads: Record<string, Thread[]>;
  live: Record<string, ThreadLiveStatus | undefined>;
  tomtes: TomteRecord[];
  userQuestions: Record<string, UserQuestion[] | undefined>;
  secretReqs: Record<string, SecretRequest[] | undefined>;
  onSelectThread: (threadId: string) => void;
  onSelectTomte: (tomteId: string) => void;
}) {
  const radar = useMemo(
    () =>
      collectLiveRadarItems({
        threads,
        live,
        tomtes,
        userQuestions,
        secretReqs,
      }),
    [threads, live, tomtes, userQuestions, secretReqs],
  );

  if (radar.totalCount === 0) {
    return (
      <section
        className="rr-widget rr-radar rr-radar-idle"
        data-rail-widget="radar"
        aria-label="Live Radar"
      >
        <div className="rr-radar-quiet" data-radar-quiet>
          <span className="rr-radar-quiet-dot" aria-hidden="true" />
          <span className="rr-radar-quiet-title">Live Radar</span>
          <span className="rr-radar-quiet-pill">All quiet</span>
        </div>
      </section>
    );
  }

  return (
    <section
      className="rr-widget rr-radar"
      data-rail-widget="radar"
      aria-label="Live Radar"
    >
      <div className="rr-widget-head">
        <span className="rr-widget-title">Live Radar</span>
        <span className="rr-widget-pill rr-pill-live">{radar.totalCount}</span>
      </div>
      <div className="rr-list">
        {radar.visible.map((item) => (
          <button
            key={item.id}
            type="button"
            className={`rr-row rr-radar-row rr-radar-${item.status}`}
            data-radar-item={item.id}
            onClick={() => {
              if (item.tomteId) onSelectTomte(item.tomteId);
              else if (item.threadId) onSelectThread(item.threadId);
            }}
            title={item.subtitle ? `${item.title} (${item.subtitle})` : item.title}
          >
            <span className={`rr-dot rr-dot-${item.status}`} aria-hidden="true" />
            <span className="rr-row-main">
              <span className="rr-row-title">{item.title}</span>
              {item.subtitle && (
                <span className="rr-row-sub">{item.subtitle}</span>
              )}
            </span>
            <span className={`rr-badge rr-badge-${item.status}`}>
              {item.kind === "subagent" ? `sub · ${item.status}` : item.status}
            </span>
          </button>
        ))}
        {radar.overflowCount > 0 && (
          <div className="rr-overflow-note">+{radar.overflowCount} more active</div>
        )}
      </div>
    </section>
  );
}

// -----------------------------------------------------------------------------
// 2. Open PRs & CI
// -----------------------------------------------------------------------------

export type CiBadgeTone = "green" | "amber" | "red";

export function classifyCiState(ciState: string | undefined | null): {
  tone: CiBadgeTone;
  label: string;
} {
  const s = (ciState ?? "").trim().toLowerCase();
  if (
    s === "success" ||
    s === "passed" ||
    s === "pass" ||
    s === "green" ||
    s === "clean"
  ) {
    return { tone: "green", label: "CI green" };
  }
  if (
    s === "failure" ||
    s === "failed" ||
    s === "error" ||
    s === "red" ||
    s === "cancelled" ||
    s === "timed_out"
  ) {
    return { tone: "red", label: "CI failing" };
  }
  return { tone: "amber", label: s || "CI pending" };
}

export interface OpenPrWidgetItem {
  pr: ThreadPullRequest;
  ci: { tone: CiBadgeTone; label: string };
  safeUrl: string | null;
}

export function collectOpenPulls(
  threadPulls: Record<string, ThreadPullsResponse | undefined>,
): { visible: OpenPrWidgetItem[]; overflowCount: number; totalCount: number } {
  const seenIds = new Set<string>();
  const items: OpenPrWidgetItem[] = [];

  for (const resp of Object.values(threadPulls)) {
    if (!resp?.pulls) continue;
    for (const pr of resp.pulls) {
      if (seenIds.has(pr.id)) continue;
      if (pr.merged) continue;
      const st = (pr.pr_state ?? "").trim().toLowerCase();
      if (st !== "open" && st !== "") continue;
      if (pr.watch_state === "settled") continue;
      seenIds.add(pr.id);
      items.push({
        pr,
        ci: classifyCiState(pr.ci_state),
        safeUrl: safeHttpUrl(pr.web_url),
      });
    }
  }

  // Sort failing first, then escalated, then watching, then newest updated_at.
  const toneRank: Record<CiBadgeTone, number> = { red: 0, amber: 1, green: 2 };
  items.sort((a, b) => {
    const escalateDelta =
      Number(Boolean(b.pr.escalated)) - Number(Boolean(a.pr.escalated));
    if (escalateDelta !== 0) return escalateDelta;
    const toneDelta = toneRank[a.ci.tone] - toneRank[b.ci.tone];
    if (toneDelta !== 0) return toneDelta;
    return (b.pr.updated_at || "").localeCompare(a.pr.updated_at || "");
  });

  return {
    visible: items.slice(0, PRS_MAX_ROWS),
    overflowCount: Math.max(0, items.length - PRS_MAX_ROWS),
    totalCount: items.length,
  };
}

export function OpenPrsWidget({
  threadPulls,
  onSelectThread,
}: {
  threadPulls: Record<string, ThreadPullsResponse | undefined>;
  onSelectThread: (threadId: string) => void;
}) {
  const prs = useMemo(() => collectOpenPulls(threadPulls), [threadPulls]);

  return (
    <section
      className="rr-widget rr-prs"
      data-rail-widget="prs"
      aria-label="Open PRs and CI"
    >
      <div className="rr-widget-head">
        <span className="rr-widget-title">Open PRs &amp; CI</span>
        {prs.totalCount > 0 && (
          <span className="rr-widget-pill">{prs.totalCount}</span>
        )}
      </div>

      {prs.totalCount === 0 ? (
        <div className="rr-empty">No open watched PRs</div>
      ) : (
        <div className="rr-list">
          {prs.visible.map(({ pr, ci, safeUrl }) => (
            <div key={pr.id} className="rr-pr-row" data-rr-pr={pr.id}>
              <button
                type="button"
                className="rr-row rr-pr-jump"
                data-pull={pr.id}
                data-pull-state={pr.pr_state || "open"}
                onClick={() => onSelectThread(pr.thread_id)}
                title={`${pr.title} (${pr.head_ref} → ${pr.base_ref})`}
              >
                <span className="rr-pr-num">#{pr.number}</span>
                <span className="rr-row-main">
                  <span className="rr-row-title">{pr.title}</span>
                  <span className="rr-row-sub">{pr.head_ref}</span>
                  {pr.author && <span className="rr-row-sub">{pr.author}</span>}
                </span>
                <span className={`rr-ci-badge rr-ci-${ci.tone}`}>
                  {ci.label}
                </span>
              </button>
              {safeUrl && (
                <a
                  className="rr-ext-link"
                  href={safeUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                  title="Open PR in forge"
                  aria-label={`Open PR #${pr.number} in browser`}
                >
                  ↗
                </a>
              )}
            </div>
          ))}
          {prs.visible
            .filter(({ pr }) => Boolean(pr.last_poll_error))
            .map(({ pr }) => (
              <div
                key={`err-${pr.id}`}
                className="rr-poll-error"
                data-pull-error={pr.id}
              >
                <span className="rr-poll-error-note">
                  poll failed{pr.escalated ? " (escalated)" : ""}
                </span>
                <span className="rr-poll-error-msg" title={pr.last_poll_error}>
                  {pr.last_poll_error}
                </span>
              </div>
            ))}
          {prs.overflowCount > 0 && (
            <div className="rr-overflow-note">+{prs.overflowCount} more PRs</div>
          )}
        </div>
      )}
    </section>
  );
}

// -----------------------------------------------------------------------------
// 3. Compact Voice Dock
// -----------------------------------------------------------------------------

// Quick-cadence pills (Wave 36): the four snappy presets operators cycle
// between; 1.15× is the default natural cadence on Kokoro `af_heart`.
export const VOICE_SPEED_PRESETS = [1.0, 1.15, 1.25, 1.35] as const;

export function CompactVoiceDockWidget({
  active,
  voice,
  voices,
  onChangeVoice,
}: {
  active: boolean;
  voice: string;
  voices: VoiceOption[];
  onChangeVoice: (nextVoice: string) => void;
}) {
  const { status } = useVoiceStatus();
  const [latencyMs, setLatencyMs] = useState<number | null>(null);
  const [testing, setTesting] = useState(false);
  const [speaking, setSpeaking] = useState(false);
  const [testError, setTestError] = useState<string | null>(null);
  const playerRef = useRef<VoicePlaybackController | null>(null);
  // Quick speech cadence speed (persisted `wb.voiceSpeed`, default 1.15×).
  const [speed, setSpeedState] = useState<number>(() => loadVoiceSpeed());
  const setSpeed = (next: number): void => {
    saveVoiceSpeed(next);
    setSpeedState(loadVoiceSpeed());
  };

  if (!playerRef.current) {
    playerRef.current = new VoicePlaybackController((next) => {
      setSpeaking(next);
    });
  }

  useEffect(() => {
    return () => {
      playerRef.current?.stop();
    };
  }, []);

  // Measure probe latency once when the drawer opens.
  useEffect(() => {
    if (!active) return;
    const ac = new AbortController();
    const start = Date.now();
    fetchVoiceStatus(ac.signal)
      .then((res) => {
        if (!ac.signal.aborted && res.available) {
          const reported =
            typeof res.latency_ms === "number" && Number.isFinite(res.latency_ms) && res.latency_ms >= 0
              ? Math.round(res.latency_ms)
              : Math.max(1, Date.now() - start);
          setLatencyMs(reported);
        } else if (!ac.signal.aborted) {
          setLatencyMs(null);
        }
      })
      .catch(() => {
        // Offline degrades cleanly via VoiceContext status.
      });
    return () => ac.abort();
  }, [active]);

  const available = Boolean(status?.available);
  const displayLatencyMs =
    latencyMs ??
    (typeof status?.latency_ms === "number" && Number.isFinite(status.latency_ms)
      ? Math.round(status.latency_ms)
      : null);
  const engineSummary = !status
    ? "Probing…"
    : !available
      ? status.reason === "not_configured"
        ? "Not configured"
        : status.reason === "unreachable"
          ? "Unreachable"
          : "Voice offline"
      : [
          status.stt_loaded ? "STT" : null,
          status.tts_loaded ? status.tts_backend || "TTS" : null,
        ]
          .filter(Boolean)
          .join(" · ") || "Ready";

  const handleTestSpeaker = async (): Promise<void> => {
    if (speaking) {
      playerRef.current?.stop();
      return;
    }
    setTesting(true);
    setTestError(null);
    try {
      await playerRef.current?.speak(
        "Workbench voice dock online.",
        voice || undefined,
        { speed },
      );
    } catch (err) {
      setTestError(err instanceof Error ? err.message : "Voice test failed");
    } finally {
      setTesting(false);
    }
  };

  return (
    <section
      className="rr-widget rr-voice"
      data-rail-widget="voice"
      aria-label="Voice Dock"
    >
      <div className="rr-widget-head">
        <span className="rr-widget-title">Voice Dock</span>
        <span className="rr-voice-pills">
          <span
            className={
              "rr-voice-engine" + (available ? " is-up" : " is-off")
            }
            data-voice-dock-engine
          >
            {engineSummary}
          </span>
          {available && displayLatencyMs !== null && (
            <span className="rr-voice-lat" data-voice-dock-latency>
              {displayLatencyMs}ms
            </span>
          )}
        </span>
      </div>

      <div className="rr-voice-controls">
        <select
          className="rr-voice-select"
          aria-label="Voice selection"
          value={voice}
          disabled={voices.length === 0}
          onChange={(e) => onChangeVoice(e.target.value)}
        >
          {voices.length === 0 ? (
            <option value="">Default voice</option>
          ) : (
            voices.map((v) => (
              <option key={v.id} value={v.id}>
                {v.label}
              </option>
            ))
          )}
        </select>

        <button
          type="button"
          className={
            "rr-voice-test-btn" + (speaking ? " is-speaking" : "")
          }
          data-voice-dock-test
          disabled={!available || testing}
          onClick={() => void handleTestSpeaker()}
          title="Play a quick voice test"
        >
          {speaking ? "Stop" : testing ? "…" : "Test Speaker"}
        </button>
      </div>

        <div className="rr-voice-speed-row" data-voice-dock-speed>
          {VOICE_SPEED_PRESETS.map((preset) => (
            <button
              key={preset}
              type="button"
              className={
                "rr-voice-speed-pill" +
                (Math.abs(speed - preset) < 0.001 ? " is-active" : "")
              }
              data-voice-speed-pill={preset}
              aria-pressed={Math.abs(speed - preset) < 0.001}
              onClick={() => setSpeed(preset)}
              title={`Speak at ${preset.toFixed(2)}× cadence`}
            >
              {preset.toFixed(2)}×
            </button>
          ))}
        </div>

        {testError && <div className="rr-inline-err">{testError}</div>}
    </section>
  );
}

// -----------------------------------------------------------------------------
// 4. Next Up (Active Loops + Next max 3 Scheduled / Tomte Runs)
// -----------------------------------------------------------------------------

export interface NextUpRunItem {
  id: string;
  kind: "loop" | "schedule" | "tomte";
  title: string;
  badge: string;
  countdown: string;
  targetAtMs: number;
  threadId?: string;
  tomteId?: string;
}

export function formatCountdown(
  isoTarget: string | null | undefined,
  nowMs: number = Date.now(),
): string {
  if (!isoTarget) return "scheduled";
  const targetMs = Date.parse(isoTarget);
  if (!Number.isFinite(targetMs)) return "scheduled";
  const diffSec = Math.round((targetMs - nowMs) / 1000);
  if (diffSec <= 0) return "due now";
  if (diffSec < 60) return `in ${diffSec}s`;
  const mins = Math.floor(diffSec / 60);
  if (mins < 60) return `in ${mins}m`;
  const hrs = Math.floor(mins / 60);
  const remMins = mins % 60;
  if (hrs < 24) return remMins > 0 ? `in ${hrs}h ${remMins}m` : `in ${hrs}h`;
  const days = Math.floor(hrs / 24);
  return `in ${days}d`;
}

export function buildNextUpItems(params: {
  scheduledTasks: Record<string, ScheduledTask[] | undefined>;
  tomtes: TomteRecord[];
  activeLoops?: LoopRun[];
  nowMs?: number;
}): { loops: NextUpRunItem[]; upcoming: NextUpRunItem[] } {
  const nowMs = params.nowMs ?? Date.now();
  const loops: NextUpRunItem[] = [];
  const seenLoopIds = new Set<string>();

  for (const loop of params.activeLoops ?? []) {
    if (loop.status !== "running" && loop.status !== "pending") continue;
    seenLoopIds.add(loop.id);
    loops.push({
      id: loop.id,
      kind: "loop",
      title: loop.goal || loop.kind,
      badge: `${loop.current_iteration}/${loop.max_iterations}`,
      countdown: loop.status,
      targetAtMs: 0,
      threadId: loop.thread_id,
    });
  }

  for (const tomte of params.tomtes) {
    const al = tomte.active_loop;
    if (al && !seenLoopIds.has(al.id)) {
      seenLoopIds.add(al.id);
      loops.push({
        id: al.id,
        kind: "loop",
        title: `${tomte.name}${al.preset ? ` · ${al.preset}` : ""}`,
        badge: `${al.iteration}/${al.max_iterations}`,
        countdown: al.status,
        targetAtMs: 0,
        tomteId: tomte.id,
        threadId: tomte.thread_id,
      });
    }
  }

  const upcomingCandidates: NextUpRunItem[] = [];

  for (const list of Object.values(params.scheduledTasks)) {
    for (const task of list ?? []) {
      if (!task.enabled || !task.next_run_at) continue;
      const ms = Date.parse(task.next_run_at);
      if (!Number.isFinite(ms)) continue;
      upcomingCandidates.push({
        id: task.id,
        kind: "schedule",
        title: task.title || task.prompt,
        badge: task.schedule_type,
        countdown: formatCountdown(task.next_run_at, nowMs),
        targetAtMs: ms,
        threadId: task.bound_thread_id ?? undefined,
      });
    }
  }

  for (const tomte of params.tomtes) {
    if (tomte.paused || !tomte.schedule_summary) continue;
    // TomteRecord may not always expose an ISO timestamp; place scheduled Tomtes
    // after timed tasks if no timestamp is present.
    const rawNext = (tomte as TomteRecord & { next_run_at?: string | null })
      .next_run_at;
    const ms = rawNext ? Date.parse(rawNext) : Number.MAX_SAFE_INTEGER - 1;
    upcomingCandidates.push({
      id: `tomte-sched-${tomte.id}`,
      kind: "tomte",
      title: tomte.name,
      badge: "tomte",
      countdown: rawNext
        ? formatCountdown(rawNext, nowMs)
        : tomte.schedule_summary,
      targetAtMs: Number.isFinite(ms) ? ms : Number.MAX_SAFE_INTEGER - 1,
      tomteId: tomte.id,
      threadId: tomte.thread_id,
    });
  }

  upcomingCandidates.sort((a, b) => a.targetAtMs - b.targetAtMs);

  return {
    loops,
    upcoming: upcomingCandidates.slice(0, NEXT_UP_MAX_RUNS),
  };
}

export function NextUpWidget({
  active,
  selectedThreadId,
  scheduledTasks,
  tomtes,
  onSelectThread,
  onSelectTomte,
}: {
  active: boolean;
  selectedThreadId: string | null;
  scheduledTasks: Record<string, ScheduledTask[] | undefined>;
  tomtes: TomteRecord[];
  onSelectThread: (threadId: string) => void;
  onSelectTomte: (tomteId: string) => void;
}) {
  const [threadLoops, setThreadLoops] = useState<LoopRun[]>([]);
  const [nowMs, setNowMs] = useState(() => Date.now());

  useEffect(() => {
    if (!active) return;
    const id = window.setInterval(() => setNowMs(Date.now()), 15_000);
    return () => window.clearInterval(id);
  }, [active]);

  useEffect(() => {
    if (!active || !selectedThreadId) {
      setThreadLoops([]);
      return;
    }
    const ac = new AbortController();
    loopsApi
      .listThreadLoops(selectedThreadId, false, { signal: ac.signal })
      .then((res) => {
        if (!ac.signal.aborted) setThreadLoops(res.loops ?? []);
      })
      .catch(() => {
        if (!ac.signal.aborted) setThreadLoops([]);
      });
    return () => ac.abort();
  }, [active, selectedThreadId]);

  const { loops, upcoming } = useMemo(
    () =>
      buildNextUpItems({
        scheduledTasks,
        tomtes,
        activeLoops: threadLoops,
        nowMs,
      }),
    [scheduledTasks, tomtes, threadLoops, nowMs],
  );

  const total = loops.length + upcoming.length;

  return (
    <section
      className="rr-widget rr-nextup"
      data-rail-widget="nextup"
      aria-label="Next Up"
    >
      <div className="rr-widget-head">
        <span className="rr-widget-title">Next Up</span>
        {total > 0 && <span className="rr-widget-pill">{total}</span>}
      </div>

      {total === 0 ? (
        <div className="rr-empty">No active loops or upcoming runs</div>
      ) : (
        <div className="rr-list">
          {loops.map((item) => (
            <button
              key={item.id}
              type="button"
              className="rr-row rr-nextup-loop"
              data-nextup-loop={item.id}
              onClick={() => {
                if (item.tomteId) onSelectTomte(item.tomteId);
                else if (item.threadId) onSelectThread(item.threadId);
              }}
            >
              <span className="rr-dot rr-dot-running" aria-hidden="true" />
              <span className="rr-row-main">
                <span className="rr-row-title">{item.title}</span>
                <span className="rr-row-sub">loop · {item.countdown}</span>
              </span>
              <span className="rr-badge rr-badge-loop">{item.badge}</span>
            </button>
          ))}
          {upcoming.map((item) => (
            <button
              key={item.id}
              type="button"
              className="rr-row rr-nextup-run"
              data-nextup-run={item.id}
              onClick={() => {
                if (item.tomteId) onSelectTomte(item.tomteId);
                else if (item.threadId) onSelectThread(item.threadId);
              }}
            >
              <span className="rr-dot rr-dot-sched" aria-hidden="true" />
              <span className="rr-row-main">
                <span className="rr-row-title">{item.title}</span>
                <span className="rr-row-sub">{item.badge}</span>
              </span>
              <span className="rr-countdown">{item.countdown}</span>
            </button>
          ))}
        </div>
      )}
    </section>
  );
}
