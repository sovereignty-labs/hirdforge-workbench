import {
  Fragment,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type FormEvent,
  type KeyboardEvent,
  type ReactNode,
} from "react";
import {
  api,
  type DecisionRecord,
  type HarnessInfo,
  type HarnessModel,
  type InferenceEndpoint,
  type MessageView,
  type Project,
  type SecretRequest,
  type TurnView,
  type UserQuestion,
} from "./api";
import {
  fetchHarnessModels,
  getCachedHarnessModels,
  harnessName,
  harnessUsesEndpoint,
  projectDisplayName,
} from "./appShared";

export { harnessUsesEndpoint };
import type { ToolEvidence } from "./events";
import { HeldCardView } from "./HeldCards";
import type { ToolLine, Transcript } from "./liveState";
import { useThreadLiveStatus, useThreadTranscript } from "./liveStore";
import { clearDraft, loadDraft, saveDraft } from "./draftStorage";
import { Markdown } from "./markdown";
import { loadPreferences, subscribePreferences } from "./preferences";
import {
  ComposerShell,
  composerSendHint,
  type ComposerSendKey,
} from "./ComposerShell";
import { resolveEnterAction } from "./sendMode";
import {
  serverMoodToTomteMood,
  type CreateTomteRequest,
  type EscalateTomteRequest,
  type EscalateTomteResponse,
  type TomteAutonomy,
  type TomteDetailResponse,
  type TomteRecord,
  type TomteScheduleInput,
  type TomteServerMood,
  type UpdateTomteRequest,
} from "./modesApi";
import { QuestionCard, SecretRequestCard } from "./OperatorPanels";
import { PlanList, ThoughtFold, ToolFold, WakeFold } from "./ToolLines";
import { AssistantReplyText } from "./assistantClamp";
import { detectWake } from "./wakeFold";
import { Tomte } from "./TomteAvatar";
import {
  TomteStageGrid,
  type TomteStageGridProps,
  type TomteStageTileData,
} from "./TomteStageGrid";
import {
  MAX_TOMTE_STAGE,
  TOMTE_DRAG_MIME,
  type TomteStageState,
} from "./tomteStageState";
import {
  buildTomteTilePreview,
  journalEntryOrigin,
  messageOrigin,
  splitTalk,
} from "./tomteTalkFilter";
import { TomteSkillsPanel } from "./TomteSkillsPanel";
import {
  TOMTE_PRESETS,
  autonomyLabel,
  formatExecutionSummary,
  loopPresetLabel,
  normalizeTimesOfDay,
  type TomtePreset,
} from "./tomtePresets";
import { TomteLogTab } from "./TomteLogTab";
import { TomteSoulTab } from "./TomteSoulTab";
import { useStickToBottom } from "./useStickToBottom";
import "./tomteWorkspace.css";
import { fetchVoices, type VoiceOption } from "./voiceApi";
import {
  AutoSpeakTracker,
  VoicePlaybackController,
  loadAutoSpeakPreference,
  loadVoiceSummarizePref,
  saveAutoSpeakPreference,
  saveVoiceSummarizePref,
  unlockVoicePlayback,
} from "./voiceClient";
import { VoiceControls } from "./VoiceControls";
import {
  ArrowUpIcon,
  CloseIcon,
  MenuIcon,
  PlusIcon,
  RefreshIcon,
  StopIcon,
  formatElapsed,
  useNow,
} from "./ui";

// --- Shared helpers --------------------------------------------------------

// Fallback for renders without an App-owned stage (isolated tests): the empty
// stage — nothing tiled, nothing focused, auto-focus on.
const DEFAULT_TOMTE_STAGE_STATE: TomteStageState = {
  stageIds: [],
  focusedId: null,
  zoomedId: null,
  autoFocus: true,
};

type TomteTab = "talk" | "log" | "needs" | "skills" | "soul";
type ScheduleFormKind = "none" | "interval" | "fixed_time";

const WEEKDAYS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"] as const;

// Orpheus (voice server) voices listed first in pickers; everything else (Kokoro)
// follows alphabetically. Kept in sync with the voice server roster.
const ORPHEUS_VOICE_ORDER = ["tara", "dan", "leo", "mia", "zac", "jess", "leah", "zoe"];

const LOOP_PRESET_OPTIONS: { value: string; label: string }[] = [
  { value: "", label: "Single turn (no loop)" },
  { value: "verify-fix", label: "Verify & fix" },
  { value: "implement-review-fix", label: "Build, review & fix" },
  { value: "audit", label: "Audit only" },
];

const AUTONOMY_OPTIONS: {
  value: TomteAutonomy;
  label: string;
  hint: string;
}[] = [
  {
    value: "ask_first",
    label: "Ask before acting",
    hint: "Read-first. Edits, shell commands, and external actions hold for approval.",
  },
  {
    value: "chores",
    label: "Small chores, on its own",
    hint: "Local verification and small chores run autonomously; risky steps hold.",
  },
  {
    value: "trusted",
    label: "Broad autonomy",
    hint: "Broad sandbox autonomy across assigned projects; high-risk boundaries stay held.",
  },
];

const MOOD_LABEL: Record<TomteServerMood, string> = {
  asleep: "asleep",
  working: "working",
  done: "done",
  needs_you: "needs you",
  unwell: "unwell",
};

function errMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

function formatPresetSchedule(s: TomteScheduleInput | undefined): string {
  if (!s) return "Manual";
  if (s.type === "interval" && s.every_ms) {
    const mins = Math.round(s.every_ms / 60_000);
    if (mins >= 60 && mins % 60 === 0) return `Every ${mins / 60}h`;
    return `Every ${Math.max(1, mins)}m`;
  }
  if (s.type === "fixed_time") {
    const wd =
      Array.isArray(s.weekdays) && s.weekdays.length > 0 && s.weekdays.length < 7
        ? s.weekdays.map((d) => WEEKDAYS[d] ?? String(d)).join(", ")
        : "Daily";
    const times = normalizeTimesOfDay(s);
    return `${wd} ${times.join(", ")}`;
  }
  return "Scheduled";
}

export { normalizeScheduleTimes, normalizeTimesOfDay } from "./tomtePresets";

export const MAX_TIMES_OF_DAY = 12;

function parseScheduleSummary(summary: string | null | undefined): {
  kind: ScheduleFormKind;
  intervalMinutes: number;
  timesOfDay: string[];
  weekdays: number[];
  parsed: boolean;
} {
  const raw = (summary ?? "").trim();
  if (!raw || raw.toLowerCase() === "manual" || raw.toLowerCase() === "none") {
    return {
      kind: "none",
      intervalMinutes: 60,
      timesOfDay: ["06:00"],
      weekdays: [],
      parsed: true,
    };
  }
  const everyHour = raw.match(/^every\s+(\d+)\s*h/i);
  if (everyHour) {
    return {
      kind: "interval",
      intervalMinutes: Math.max(1, Number(everyHour[1]) * 60),
      timesOfDay: ["06:00"],
      weekdays: [],
      parsed: true,
    };
  }
  const everyMin = raw.match(/^every\s+(\d+)\s*m/i);
  if (everyMin) {
    return {
      kind: "interval",
      intervalMinutes: Math.max(1, Number(everyMin[1])),
      timesOfDay: ["06:00"],
      weekdays: [],
      parsed: true,
    };
  }
  const timeMatches = raw.match(/\d{1,2}:\d{2}/g);
  if (timeMatches && timeMatches.length > 0) {
    const timesOfDay = [...new Set(timeMatches.map((t) => {
      const [hh, mm] = t.split(":");
      return `${hh.padStart(2, "0")}:${mm}`;
    }))].sort();
    const weekdays: number[] = [];
    WEEKDAYS.forEach((day, idx) => {
      if (new RegExp(`\\b${day}\\b`, "i").test(raw)) {
        weekdays.push(idx);
      }
    });
    return {
      kind: "fixed_time",
      intervalMinutes: 60,
      timesOfDay: timesOfDay.length > 0 ? timesOfDay : ["06:00"],
      weekdays,
      parsed: true,
    };
  }
  return {
    kind: "none",
    intervalMinutes: 60,
    timesOfDay: ["06:00"],
    weekdays: [],
    parsed: false,
  };
}

export function buildScheduleInput(
  kind: ScheduleFormKind,
  intervalMinutes: number,
  timesOfDay: string[],
  weekdays: number[],
): TomteScheduleInput | null {
  if (kind === "none") return null;
  if (kind === "interval") {
    const mins = Number.isFinite(intervalMinutes)
      ? Math.max(1, Math.round(intervalMinutes))
      : 60;
    return {
      type: "interval",
      every_ms: mins * 60_000,
      enabled: true,
    };
  }
  const times = normalizeTimesOfDay({ type: "fixed_time", times_of_day: timesOfDay });
  return {
    type: "fixed_time",
    time_of_day: times[0],
    times_of_day: times,
    ...(weekdays.length > 0 ? { weekdays: [...weekdays].sort((a, b) => a - b) } : {}),
    enabled: true,
  };
}

function asDecisionRecord(raw: unknown): DecisionRecord | null {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return null;
  const obj = raw as Partial<DecisionRecord>;
  if (typeof obj.id !== "string" || typeof obj.tool !== "string") return null;
  return {
    id: obj.id,
    thread_id: typeof obj.thread_id === "string" ? obj.thread_id : "",
    session_id: typeof obj.session_id === "string" ? obj.session_id : "",
    mode: typeof obj.mode === "string" ? obj.mode : "standard",
    created_at: typeof obj.created_at === "string" ? obj.created_at : "",
    tool: obj.tool,
    args:
      obj.args && typeof obj.args === "object" && !Array.isArray(obj.args)
        ? obj.args
        : {},
    tier: typeof obj.tier === "string" ? obj.tier : "",
    rule: typeof obj.rule === "string" ? obj.rule : "",
    reason: typeof obj.reason === "string" ? obj.reason : "",
    status: obj.status ?? "pending",
    decided_at: obj.decided_at ?? null,
    verdict: obj.verdict ?? null,
    decided_reason: obj.decided_reason ?? null,
    modified_args: obj.modified_args ?? null,
    outcome: obj.outcome ?? null,
  };
}

function collectModelOptions(
  models: string[],
  endpoints: InferenceEndpoint[],
  selectedEndpointId: string,
  currentModel: string,
): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  const add = (m: string | undefined) => {
    const trimmed = (m ?? "").trim();
    if (trimmed && !seen.has(trimmed)) {
      seen.add(trimmed);
      out.push(trimmed);
    }
  };
  if (selectedEndpointId) {
    const ep = endpoints.find((e) => e.id === selectedEndpointId);
    for (const m of ep?.models ?? []) add(m);
  }
  for (const m of models) add(m);
  if (!selectedEndpointId) {
    for (const ep of endpoints) {
      if (ep.archived_at) continue;
      for (const m of ep.models ?? []) add(m);
    }
  }
  add(currentModel);
  return out;
}

// The chosen harness's own model catalog, or null when the harness uses
// Workbench's endpoint (then the local roster is the catalog). Shared by the
// create form, the Soul & Schedule editor, and the hero quick switcher, backed
// by the shared TTL-cached, inflight-deduped harness catalog fetcher.
export function useHarnessModels(harnessId: string): HarnessModel[] | null {
  const [models, setModels] = useState<HarnessModel[] | null>(() =>
    harnessUsesEndpoint(harnessId) ? null : getCachedHarnessModels(harnessId),
  );
  useEffect(() => {
    if (harnessUsesEndpoint(harnessId)) {
      setModels(null);
      return;
    }
    const cached = getCachedHarnessModels(harnessId);
    if (cached !== null) {
      setModels(cached);
      return;
    }
    let cancelled = false;
    setModels(null);
    void fetchHarnessModels(harnessId)
      .then((list) => {
        if (!cancelled) setModels(list);
      })
      .catch(() => {
        if (!cancelled) setModels([]);
      });
    return () => {
      cancelled = true;
    };
  }, [harnessId]);
  return models;
}

// The model options for one Tomte harness/model selection: the chosen
// harness's own catalog when the harness does not use Workbench's endpoint,
// the local endpoint roster otherwise. The plugin catalog is authoritative —
// while it loads (or fails) the list stays empty and the harness default is
// the only choice, matching the server's "empty model -> harness default".
export function tomteModelOptions(
  harnessId: string,
  harnessModels: HarnessModel[] | null,
  models: string[],
  endpoints: InferenceEndpoint[],
  selectedEndpointId: string,
  currentModel: string,
): string[] {
  if (!harnessUsesEndpoint(harnessId)) {
    const seen = new Set<string>();
    const out: string[] = [];
    for (const m of harnessModels ?? []) {
      const trimmed = (m.value ?? "").trim();
      if (trimmed && !seen.has(trimmed)) {
        seen.add(trimmed);
        out.push(trimmed);
      }
    }
    return out;
  }
  return collectModelOptions(models, endpoints, selectedEndpointId, currentModel);
}

// --- Talk transcript helpers (ToolFold/ThoughtFold parity) -------------------

// Local models occasionally embed their reasoning as inline <think>…</think>
// (or <thinking>…</thinking>) blocks in the message text. Split those out so
// the fold renders the thought and the body stays clean Markdown.
const THINK_BLOCK_RE = /<think(?:ing)?>[\s\S]*?<\/think(?:ing)?>/gi;

export function splitThinkBlocks(text: string): {
  body: string;
  thoughts: string[];
} {
  const thoughts: string[] = [];
  const body = (text ?? "").replace(THINK_BLOCK_RE, (full) => {
    const inner = full
      .replace(/^<think(?:ing)?>/i, "")
      .replace(/<\/think(?:ing)?>$/i, "")
      .trim();
    if (inner !== "") thoughts.push(inner);
    return "";
  });
  return {
    body: body.replace(/\n[ \t]*\n[ \t]*\n+/g, "\n\n").trim(),
    thoughts,
  };
}

// Merge a turn's stored thought with any <think> blocks extracted from text,
// keeping non-empty parts in order, deduplicated.
export function mergeThoughtText(base: string, extra: string[]): string {
  const parts: string[] = [];
  const push = (v: string) => {
    const trimmed = v.trim();
    if (trimmed !== "" && !parts.includes(trimmed)) parts.push(trimmed);
  };
  push(base ?? "");
  for (const e of extra) push(e);
  return parts.join("\n\n");
}

// Tool_start/tool_end frames pair by call_id into the live tool-line shape
// (the durable log carries the same payloads as the WS frames). Mirrors the
// Projects conversation pairing so Talk turns fold identically.
export function pairToolLines(turn: TurnView): ToolLine[] {
  const byId = new Map<string, ToolLine>();
  const autoReviewOf = (
    payload: Record<string, unknown>,
  ): Record<string, unknown> | undefined => {
    const v = payload.auto_review;
    return v && typeof v === "object" && !Array.isArray(v)
      ? (v as Record<string, unknown>)
      : undefined;
  };
  for (const l of turn.tool_lines) {
    const p = l.payload as Record<string, unknown>;
    const cid = String(p.call_id ?? "");
    if (cid === "") continue;
    if (l.kind === "tool_start") {
      const autoReview = autoReviewOf(p);
      byId.set(cid, {
        call_id: cid,
        tool: String(p.tool ?? ""),
        args_excerpt: String(p.args_excerpt ?? ""),
        ...(p.decision_id ? { decision_id: String(p.decision_id) } : {}),
        ...(autoReview ? { auto_review: autoReview } : {}),
      });
    } else {
      const t: ToolLine = byId.get(cid) ?? {
        call_id: cid,
        tool: String(p.tool ?? ""),
        args_excerpt: "",
      };
      const unrouted = p.unrouted === true;
      const autoReview = autoReviewOf(p);
      t.unrouted = t.unrouted === true || unrouted;
      if (t.auto_review === undefined && autoReview !== undefined) {
        t.auto_review = autoReview;
      }
      t.end = {
        ok: Boolean(p.ok),
        duration_ms: Number(p.duration_ms ?? 0),
        evidence: (p.evidence ?? {}) as ToolEvidence,
        ...(unrouted ? { unrouted: true } : {}),
        ...(autoReview ? { auto_review: autoReview } : {}),
      };
      byId.set(cid, t);
    }
  }
  return [...byId.values()];
}

// The one-click model switch payload: persist the model, and pin the endpoint
// when exactly one live endpoint serves it (so the roster stays coherent).
// Endpoint pinning only applies to harnesses that use the local roster; a
// harness model (antigravity/claude-code) must never gain an endpoint_id.
export function resolveQuickModelUpdate(
  nextModel: string,
  endpoints: InferenceEndpoint[],
  usesEndpoint = true,
): UpdateTomteRequest {
  if (!usesEndpoint) {
    return { model: nextModel };
  }
  const matched = endpoints.find((ep) => (ep.models ?? []).includes(nextModel));
  return {
    model: nextModel,
    ...(matched !== undefined ? { endpoint_id: matched.id } : {}),
  };
}

// --- Talk live stream card (ChatWorkspace parity) ----------------------------

// The running turn's plan, thought, and tools fold into the shared summaries;
// the streaming text renders as Markdown with any inline <think> blocks moved
// into the thought fold. Working state carries elapsed time; the done row is
// the evidence chip (N tools · duration).
export function TomteTalkStream({
  liveKey,
  transcript,
  working,
  held,
  name,
  startedAt,
}: {
  liveKey: string;
  transcript: Transcript;
  working: boolean;
  held: boolean;
  name: string;
  startedAt?: string;
}) {
  const now = useNow(working);
  const startedMs = startedAt ? Date.parse(startedAt) : NaN;
  const elapsedMs = Number.isFinite(startedMs)
    ? Math.max(0, now - startedMs)
    : NaN;
  const textSplit = splitThinkBlocks(transcript.text);
  const thought = mergeThoughtText(transcript.thought, textSplit.thoughts);
  const lastTool = transcript.tools[transcript.tools.length - 1];
  const activity =
    lastTool !== undefined &&
    lastTool.end === undefined &&
    lastTool.denied === undefined
      ? `running ${lastTool.tool}`
      : transcript.text === ""
        ? "thinking"
        : "writing";
  return (
    <div className="stream-card" data-tomte-talk-live>
      <PlanList entries={transcript.plan} />

      <ThoughtFold text={thought} />

      <ToolFold
        key={`tomte-tools:${liveKey}`}
        tools={transcript.tools}
        pinLatest
      />

      {textSplit.body !== "" && (
        <div
          className={
            "stream-text md" + (working ? " is-streaming" : "")
          }
          data-stream-text
        >
          <Markdown text={textSplit.body} />
        </div>
      )}

      {working && (
        <div
          className={"working" + (held ? " waiting" : "")}
          data-working
          aria-live="polite"
        >
          <span
            className={"dot " + (held ? "dot-wait" : "dot-live")}
            aria-hidden="true"
          />
          <span className="working-text">
            {held ? "waiting for your decision" : `${name} ${activity}…`}
          </span>
          {Number.isFinite(elapsedMs) && (
            <span className="meta-item mono">{formatElapsed(elapsedMs)}</span>
          )}
        </div>
      )}

      {transcript.done !== null && (
        <div className="view-sub" data-done-row>
          {transcript.done.ok ? (
            <span className="pill pill-live" data-done-badge>
              <span className="dot dot-ok" aria-hidden="true" />
              done
            </span>
          ) : (
            <span className="pill pill-stopping" data-done-badge>
              <span className="dot dot-err" aria-hidden="true" />
              failed
            </span>
          )}
          {transcript.done.evidence.tool_calls > 0 && (
            <span className="chip chip-ev" data-evidence-chip>
              {transcript.done.evidence.tool_calls} tools
            </span>
          )}
          <span className="chip chip-ev" data-evidence-chip>
            {transcript.done.evidence.duration_ms}ms
          </span>
          {transcript.done.error !== undefined && (
            <span className="meta">{transcript.done.error}</span>
          )}
        </div>
      )}
    </div>
  );
}

// Terminal Talk turns with NO assistant message (interrupted by a server
// restart, stopped, or errored mid-turn) still render their tool folds and an
// honest quiet notice, instead of vanishing silently. `running` and unknown
// turns are never treated as "no reply" — the live card owns those.
export function terminalTurnWithoutReply(
  turn: TurnView,
): turn is TurnView & { state: "stopped" | "error" | "finished" } {
  return (
    turn.state === "stopped" ||
    turn.state === "error" ||
    turn.state === "finished"
  );
}

// The one calm notice line for a terminal turn that produced no reply.
export function noReplyNotice(turn: TurnView): string {
  if (turn.state === "stopped") {
    return turn.stop_reason === "server_restart"
      ? "Interrupted by a server restart before replying."
      : "Stopped before replying.";
  }
  if (turn.state === "error") {
    return "Stopped with an error before replying.";
  }
  return "Finished with no reply.";
}

// Map every persisted turn that has NO assistant message in `messages` and is
// terminal (stopped / error / finished — never running/queued) to the LAST
// user message of that turn, which is where its no-reply block attaches.
export function collectNoReplyTurns(
  messages: readonly MessageView[],
  turnsById: ReadonlyMap<string, TurnView>,
): Map<string, MessageView> {
  const turnsWithReply = new Set<string>(
    messages
      .filter((m) => m.role === "assistant")
      .map((m) => m.turn_id),
  );
  const out = new Map<string, MessageView>();
  messages.forEach((m) => {
    if (m.role !== "user") return;
    const turn = turnsById.get(m.turn_id);
    if (turn === undefined || turnsWithReply.has(turn.id)) return;
    if (!terminalTurnWithoutReply(turn)) return;
    out.set(turn.id, m); // later user messages win: keep the LAST one
  });
  return out;
}

// One persisted Talk turn: the plan and tool calls fold above the reply, the
// thought folds below it. A running or unknown turn passes the reply through
// untouched (the live card owns it while it streams). Terminal turns with no
// assistant message at all render their persisted tool folds plus an honest
// inline notice (data-turn-no-reply) and, when offered, a Retry button.
export function TomteTalkTurn({
  turn,
  tools,
  thought,
  children,
  noReply = false,
  onRetry = null,
}: {
  turn: TurnView | null;
  tools: ToolLine[];
  thought: string;
  children: ReactNode;
  /** True when the turn is terminal and no assistant message exists for it. */
  noReply?: boolean;
  /** Re-send the turn's user prompt (rendered as an inline Retry button). */
  onRetry?: (() => void) | null;
}) {
  if (turn === null || turn.state === "running") {
    return <>{children}</>;
  }
  const showNoReply = noReply === true;
  const showRetry =
    showNoReply &&
    onRetry != null &&
    (turn.state === "stopped" || turn.state === "error");
  return (
    <div className="tomte-talk-turn" data-tomte-talk-turn={turn.id}>
      <PlanList entries={turn.plan ?? []} />
      <ToolFold tools={tools} defaultCollapsed />
      {showNoReply ? (
        <div className="tomte-turn-no-reply" data-turn-no-reply={turn.state}>
          <span className="tomte-turn-no-reply-text">{noReplyNotice(turn)}</span>
          {showRetry && (
            <button
              type="button"
              className="btn btn-quiet tomte-turn-retry"
              data-turn-retry={turn.id}
              onClick={() => onRetry?.()}
            >
              Retry
            </button>
          )}
        </div>
      ) : (
        children
      )}
      <ThoughtFold text={thought} />
    </div>
  );
}

// --- Quick local model roster switcher ---------------------------------------

// Compact one-click switcher for the Hero meta bar: shows the active model and
// every live roster option, persisting the pick immediately on change.
export function TomteModelSwitcher({
  name,
  options,
  value,
  busy,
  defaultLabel = "server default",
  onSwitch,
}: {
  name: string;
  options: string[];
  value: string;
  busy: boolean;
  defaultLabel?: string;
  onSwitch: (model: string) => void;
}) {
  return (
    <label className="tomte-model-switch" data-tomte-model-switch>
      <span className="tomte-model-switch-label">model</span>
      <select
        className="tomte-model-select"
        data-tomte-model-select={name}
        value={value}
        disabled={busy}
        aria-label={`Active model for ${name}`}
        title={busy ? "Saving model switch…" : "Switch this tomte's model"}
        onChange={(ev) => onSwitch(ev.target.value)}
      >
        <option value="">{defaultLabel}</option>
        {options.map((m) => (
          <option key={m} value={m}>
            {m}
          </option>
        ))}
      </select>
      {busy && (
        <span
          className="dot dot-live tomte-model-busy"
          aria-hidden="true"
          data-tomte-model-busy
        />
      )}
    </label>
  );
}

// --- Left Rail Sidebar (TomteSidebar) --------------------------------------

export interface TomteSidebarProps {
  tomtes: TomteRecord[];
  selectedTomteId: string | null;
  /** 1-based Stage slot number per staged Tomte ID (absent = not staged). */
  stageIndexById?: Record<string, number>;
  stageFull?: boolean;
  /** Click a row: focus the tile when staged, otherwise select + full tile. */
  onSelectTomte: (id: string) => void;
  onNewTomte: () => void;
  /** "+" pin button: put this Tomte on the Stage (1–8). */
  onStageTomte?: (id: string) => void;
  /** Drag bookkeeping: the ref-based fallback carrier for rail→stage drops. */
  onTomteDragStart?: (id: string) => void;
  onTomteDragEnd?: () => void;
  /** Mobile: open the app-level rail drawer (phone has no visible rail). */
  onOpenMobileRail?: () => void;
}

export function TomteSidebar({
  tomtes,
  selectedTomteId,
  stageIndexById = {},
  stageFull = false,
  onSelectTomte,
  onNewTomte,
  onStageTomte,
  onTomteDragStart,
  onTomteDragEnd,
  onOpenMobileRail,
}: TomteSidebarProps) {
  return (
    <div className="tomte-rail-section" data-tomte-sidebar>
      <div className="tomte-rail-head">
        {onOpenMobileRail ? (
          <button
            type="button"
            className="icon-btn mobile-only"
            aria-label="open tomte menu"
            data-tomte-mobile-menu
            onClick={onOpenMobileRail}
          >
            <MenuIcon />
          </button>
        ) : null}
        <button
          type="button"
          className="btn tomte-new-btn"
          data-new-tomte
          onClick={onNewTomte}
        >
          <PlusIcon />
          <span>New Tomte</span>
        </button>
      </div>
      <div className="tomte-roster" role="list" aria-label="Tomte roster">
        {tomtes.length === 0 ? (
          <div className="tomte-roster-empty">
            No tomtes yet. Pick a preset to summon your first watch-spirit.
          </div>
        ) : (
          tomtes.map((t) => {
            const attentionCount =
              (t.pending_holds ?? 0) + (t.pending_questions ?? 0);
            const selected = t.id === selectedTomteId;
            const slot = stageIndexById[t.id];
            const staged = slot !== undefined && slot !== null;
            return (
              <div
                key={t.id}
                role="listitem"
                className={
                  "tomte-row" +
                  (selected ? " selected" : "") +
                  (t.paused ? " paused" : "") +
                  (t.mood === "needs_you" || attentionCount > 0
                    ? " needs-you"
                    : "") +
                  (staged ? " staged" : "")
                }
                data-tomte-row={t.id}
                aria-current={selected ? "page" : undefined}
                title={`${t.name} — ${t.role} (${MOOD_LABEL[t.mood]}${t.paused ? ", paused" : ""}${staged ? `, Stage #${slot}` : ""})`}
                draggable
                onDragStart={(ev) => {
                  onTomteDragStart?.(t.id);
                  try {
                    ev.dataTransfer.setData(TOMTE_DRAG_MIME, t.id);
                    ev.dataTransfer.setData("text/plain", t.name);
                    ev.dataTransfer.effectAllowed = "move";
                    ev.dataTransfer.dropEffect = "move";
                  } catch {
                    // Synthetic drag (tests): the ref still carries the id.
                  }
                }}
                onDragEnd={() => onTomteDragEnd?.()}
                onClick={() => onSelectTomte(t.id)}
              >
                <span className="tomte-row-avatar" aria-hidden="true">
                  <Tomte
                    mood={serverMoodToTomteMood(t.mood)}
                    size={28}
                    showParticles={false}
                    identityId={t.id}
                  />
                </span>
                <span className="tomte-row-main">
                  <span className="tomte-row-name">{t.name}</span>
                  <span className="tomte-row-role">{t.role}</span>
                </span>
                {staged ? (
                  <span className="tomte-stage-slot" data-tomte-stage-slot={t.id}>
                    #{slot}
                  </span>
                ) : null}
                {attentionCount > 0 && (
                  <span
                    className="tomte-hold-badge"
                    data-tomte-hold-badge={t.id}
                    title={`${attentionCount} waiting for operator`}
                  >
                    {attentionCount}
                  </span>
                )}
                {onStageTomte ? (
                  <button
                    type="button"
                    className="btn-mini tomte-stage-add"
                    data-tomte-stage-add={t.id}
                    disabled={stageFull && !staged}
                    title={
                      staged
                        ? `Focus Stage slot #${slot}`
                        : stageFull
                          ? `Stage is full (${MAX_TOMTE_STAGE})`
                          : "Add to Stage"
                    }
                    onClick={(ev) => {
                      ev.stopPropagation();
                      onStageTomte(t.id);
                    }}
                  >
                    +
                  </button>
                ) : null}
              </div>
            );
          })
        )}
      </div>
    </div>
  );
}

// --- Main Workspace (TomteWorkspace) ---------------------------------------

/**
 * Pure keydown contract for the Talk composer's <textarea> (Wave 3D), so
 * Node-only unit tests can exercise EVERY Enter branch without jsdom or a
 * synthetic DOM event. It wraps sendMode.resolveEnterAction and turns its
 * outcome into the exact decision the keydown handler applies:
 *
 *   - non-Enter keys, and Enter mid-IME-composition -> null (handler does
 *     nothing at all; no preventDefault, no send).
 *   - resolveEnterAction "send"   -> { submit: true, mode: undefined }
 *                                    (idle: a fresh turn, plain Enter)
 *   - resolveEnterAction "queue"  -> { submit: true, mode: "queue" }
 *                                    (a turn is running: plain Enter queues)
 *   - resolveEnterAction "steer"  -> { submit: true, mode: "steer" }
 *                                    (a turn is running: Alt/Ctrl/Cmd+Enter)
 *   - resolveEnterAction "none"   -> { submit: false } (newline; Shift+Enter,
 *                                    or a plain Enter on the "mod-enter"
 *                                    preference while idle)
 */
export interface TalkKeyDownEvent {
  key: string;
  shiftKey?: boolean;
  altKey?: boolean;
  ctrlKey?: boolean;
  metaKey?: boolean;
  /** KeyboardEvent.nativeEvent.isComposing — mid-IME Enter never sends. */
  isComposing?: boolean;
}

export interface TalkKeyDownState {
  /** Is a turn running? (sendingTalk || talkWorking) */
  running: boolean;
  /** The user's send-key preference ("enter" or "mod-enter"). */
  sendKey: "enter" | "mod-enter";
}

export type TalkKeyDownDecision =
  | null // handler returns without touching the event
  | { submit: false } // insert a newline (browser default text behavior)
  | { submit: true; mode: "steer" | "queue" | undefined };

export function talkKeyDownAction(
  ev: TalkKeyDownEvent,
  state: TalkKeyDownState,
): TalkKeyDownDecision {
  if (ev.key !== "Enter" || ev.isComposing) return null;
  const action = resolveEnterAction({
    running: state.running,
    shiftKey: ev.shiftKey,
    altKey: ev.altKey,
    ctrlKey: ev.ctrlKey,
    metaKey: ev.metaKey,
    sendKey: state.sendKey,
  });
  switch (action.kind) {
    case "send":
      return { submit: true, mode: undefined };
    case "queue":
      return { submit: true, mode: "queue" };
    case "steer":
      return { submit: true, mode: "steer" };
    case "none":
      return { submit: false };
  }
}

export interface TomteWorkspaceProps {
  tomtes: TomteRecord[];
  /** True once /api/v1/tomtes has resolved at least once (avoids empty/create flash on reload). */
  tomtesLoaded?: boolean;
  selectedTomteId: string | null;
  detail: TomteDetailResponse | null;
  detailLoading?: boolean;
  projects: Project[];
  harnesses: HarnessInfo[];
  endpoints: InferenceEndpoint[];
  models: string[];
  defaultModel: string;
  talkMessages: MessageView[];
  /** True once msgs[activeTomte.thread_id] has loaded so AutoSpeakTracker never
   *  seeds an empty list during a Tomte switch and replays old replies. */
  talkMessagesLoaded?: boolean;
  createOpen: boolean;
  onCloseCreate: () => void;
  onOpenCreate: () => void;
  onRefreshTomte: (id: string) => Promise<void>;
  onCreateTomte: (req: CreateTomteRequest) => Promise<TomteRecord>;
  onUpdateTomte: (id: string, req: UpdateTomteRequest) => Promise<TomteRecord>;
  onDeleteTomte: (id: string) => Promise<void>;
  onPauseTomte: (id: string) => Promise<void>;
  onWakeTomte: (id: string) => Promise<void>;
  onRunNow: (id: string, prompt?: string) => Promise<void>;
  onEscalate: (
    id: string,
    req: EscalateTomteRequest,
  ) => Promise<EscalateTomteResponse>;
  onOpenEscalated: (resp: EscalateTomteResponse) => void;
  onDecideHeld: (
    threadId: string,
    decisionId: string,
    decision: "approve" | "modify" | "reject",
    reason?: string,
    modifiedArgs?: Record<string, unknown>,
  ) => Promise<void>;
  onAnswerQuestion: (
    threadId: string,
    questionId: string,
    answers: Record<string, string[]>,
  ) => Promise<void>;
  onSendTalk: (
    threadId: string,
    text: string,
    voiceCall?: boolean,
    mode?: "steer" | "queue",
  ) => Promise<void>;
  onStopTalk: (threadId: string) => Promise<void>;
  /** Per-thread pending holds (for the Stage tiles' Approve/Deny bars). */
  heldByThread?: Record<string, import("./api").DecisionRecord[]>;
  /** Per-thread live session status (the Stage's running indicators). */
  runningByThread?: Record<string, boolean>;
  /** Per-thread pending user-question counts (Stage alert tags). */
  questionCountsByThread?: Record<string, number>;
  /** Previews for staged Tomtes whose talk thread is not loaded yet. */
  previewsByThread?: Record<
    string,
    Array<{ id: string; role: string; text: string; kind?: string }>
  >;
  /** Which Tomte is currently speaking (sprite talk animation). */
  speakingTomteId?: string | null;
  /** App-owned Stage state (App.tsx is the single wb.tomteStage.v1 owner).
   *  Optional so isolated renders (tests) fall back to an empty stage. */
  stage?: TomteStageState;
  /** Tile id currently flash-highlighted (App-owned). */
  stageFlashId?: string | null;
  /** Projects parity: >= 2 staged tiles means full-bleed grid mode — the
   *  hero + tabs are replaced by the Stage grid filling <main>. */
  isTiled?: boolean;
  /** Tile a Tomte onto the Stage (drop from the rail, or "+"). */
  onStageTomte?: (id: string) => void;
  onRemoveFromStage?: (id: string) => void;
  onFocusStage?: (id: string) => void;
  onToggleZoomStage?: (id: string) => void;
  onReorderStage?: (fromId: string, toId: string) => void;
  onToggleStageAutoFocus?: () => void;
  /** Leave the tiled grid back to the single-Tomte inspector. */
  onExitStageGrid?: () => void;
  /** Ref-based fallback carrier for rail→stage drops (synthetic-safe). */
  stageDragRef?: { current: string | null };
  /** Mobile: open the app-level rail drawer (phone has no visible rail). */
  onOpenMobileRail?: () => void;
  /** Select a Tomte in the app (sidebar clicks + stage focus). */
  onSelectTomte: (id: string) => void;
}

export function TomteWorkspace({
  tomtes,
  tomtesLoaded = true,
  selectedTomteId,
  detail,
  detailLoading = false,
  projects,
  harnesses,
  endpoints,
  models,
  defaultModel,
  talkMessages,
  talkMessagesLoaded = true,
  createOpen,
  onCloseCreate,
  onOpenCreate,
  onRefreshTomte,
  onCreateTomte,
  onUpdateTomte,
  onDeleteTomte,
  onPauseTomte,
  onWakeTomte,
  onRunNow,
  onEscalate,
  onOpenEscalated,
  onDecideHeld,
  onAnswerQuestion,
  onSendTalk,
  onStopTalk,
  heldByThread = {},
  runningByThread = {},
  questionCountsByThread = {},
  previewsByThread = {},
  speakingTomteId = null,
  stage = DEFAULT_TOMTE_STAGE_STATE,
  stageFlashId = null,
  isTiled = false,
  onStageTomte,
  onRemoveFromStage,
  onFocusStage,
  onToggleZoomStage,
  onReorderStage,
  onToggleStageAutoFocus,
  onExitStageGrid,
  stageDragRef,
  onOpenMobileRail,
  onSelectTomte,
}: TomteWorkspaceProps) {
  const liveProjects = useMemo(
    () => projects.filter((p) => !p.archived_at),
    [projects],
  );

  // --- Live voice state --------------------------------------------------------
  // The App owns the Stage (single wb.tomteStage.v1 writer) and the selection;
  // the workspace only owns talk/voice playback state.
  const [voiceOptions, setVoiceOptions] = useState<VoiceOption[]>([]);
  const [voiceAvailable, setVoiceAvailable] = useState(false);
  const [autoSpeak, setAutoSpeak] = useState<boolean>(() =>
    loadAutoSpeakPreference(),
  );
  const [voiceSummarize, setVoiceSummarize] = useState<boolean>(() =>
    loadVoiceSummarizePref(),
  );
  const [speakingTomte, setSpeakingTomte] = useState<string | null>(null);
  const playerRef = useRef<VoicePlaybackController | null>(null);
  const autoSpeakTrackerRef = useRef(new AutoSpeakTracker());
  const voiceOptionsRef = useRef<VoiceOption[]>([]);
  voiceOptionsRef.current = voiceOptions;

  // Voice list: fetched once for the inspector selector + preview chips;
  // offline degrades to an empty list (VoiceControls shows its offline chip).
  useEffect(() => {
    const abort = new AbortController();
    fetchVoices(abort.signal)
      .then((res) => {
        setVoiceAvailable(!!res.available);
        setVoiceOptions(res.voices ?? []);
      })
      .catch(() => {
        setVoiceAvailable(false);
      });
    return () => abort.abort();
  }, []);

  // The App owns pruning and persistence; the workspace only forwards clean
  // actions. Defaults keep the component usable in isolation (tests).
  const addStageTomte = useCallback(
    (id: string): void => {
      if (onStageTomte) onStageTomte(id);
      else onSelectTomte(id);
    },
    [onStageTomte, onSelectTomte],
  );

  const removeStageTomte = useCallback(
    (id: string): void => {
      onRemoveFromStage?.(id);
    },
    [onRemoveFromStage],
  );

  const toggleZoomStage = useCallback(
    (id: string): void => {
      onToggleZoomStage?.(id);
    },
    [onToggleZoomStage],
  );

  const toggleStageAutoFocus = useCallback((): void => {
    onToggleStageAutoFocus?.();
  }, [onToggleStageAutoFocus]);

  // Focus a staged tile: focus it in the app AND select it (the talk target
  // follows the Stage focus).
  const focusStageTile = useCallback(
    (id: string): void => {
      if (onFocusStage) onFocusStage(id);
      else onSelectTomte(id);
    },
    [onFocusStage, onSelectTomte],
  );

  // "Open detail" (Inspect) from a Stage tile: exit the tiled grid and open
  // that Tomte's full single-Tomte inspector (Projects Inspect parity). Exit
  // FIRST so the selection lands on the single-stream view without a snap-back.
  const openTomteDetail = useCallback(
    (id: string): void => {
      onExitStageGrid?.();
      onSelectTomte(id);
    },
    [onExitStageGrid, onSelectTomte],
  );

  const projectMap = useMemo(() => {
    const map = new Map<string, Project>();
    for (const p of projects) map.set(p.id, p);
    return map;
  }, [projects]);
  const liveEndpoints = useMemo(
    () => endpoints.filter((e) => !e.archived_at),
    [endpoints],
  );
  const availableHarnesses = useMemo(() => {
    const ready = harnesses.filter((h) => h.status === "ready");
    return ready.length > 0 ? ready : harnesses;
  }, [harnesses]);

  const activeTomte: TomteRecord | null = useMemo(() => {
    if (!selectedTomteId) return null;
    if (detail?.tomte?.id === selectedTomteId) {
      return detail.tomte;
    }
    return tomtes.find((t) => t.id === selectedTomteId) ?? null;
  }, [detail, selectedTomteId, tomtes]);

  const activeDetail: TomteDetailResponse | null = useMemo(() => {
    if (!activeTomte || detail?.tomte?.id !== activeTomte.id) {
      return null;
    }
    return detail;
  }, [activeTomte, detail]);

  const talkThreadId = activeTomte?.thread_id ?? null;
  const talkLiveStatus = useThreadLiveStatus(talkThreadId);
  const talkTranscript = useThreadTranscript(talkThreadId);
  const talkLive = useMemo(
    () => ({ ...talkLiveStatus, transcript: talkTranscript }),
    [talkLiveStatus, talkTranscript],
  );

  const [banner, setBanner] = useState<string | null>(null);

  // --- Create Tomte form state ---------------------------------------------

  const firstPreset = TOMTE_PRESETS[0];
  const [selectedPresetId, setSelectedPresetId] = useState<string>(
    firstPreset?.id ?? "",
  );
  const [cName, setCName] = useState<string>(firstPreset?.name ?? "");
  const [cRole, setCRole] = useState<string>(firstPreset?.role ?? "");
  const [cSoul, setCSoul] = useState<string>(firstPreset?.soul_md ?? "");
  const [cProjectIds, setCProjectIds] = useState<string[]>([]);
  const [cHarness, setCHarness] = useState<string>("native");
  const [cEndpointId, setCEndpointId] = useState<string>("");
  const [cModel, setCModel] = useState<string>("");
  const [cAutonomy, setCAutonomy] = useState<TomteAutonomy>(
    firstPreset?.autonomy_level ?? "chores",
  );
  const [cLoopPreset, setCLoopPreset] = useState<string>(
    firstPreset?.loop_preset ?? "verify-fix",
  );
  const [cVoice, setCVoice] = useState<string>("");
  const initCreateSched = firstPreset?.default_schedule;
  const [cSchedKind, setCSchedKind] = useState<ScheduleFormKind>(
    initCreateSched?.type ?? "none",
  );
  const [cIntervalMins, setCIntervalMins] = useState<number>(
    initCreateSched?.type === "interval" && initCreateSched.every_ms
      ? Math.max(1, Math.round(initCreateSched.every_ms / 60_000))
      : 60,
  );
  const [cTimesOfDay, setCTimesOfDay] = useState<string[]>(
    initCreateSched?.type === "fixed_time"
      ? normalizeTimesOfDay(initCreateSched)
      : ["06:00"],
  );
  const [cWeekdays, setCWeekdays] = useState<number[]>(
    initCreateSched?.type === "fixed_time"
      ? (initCreateSched.weekdays ?? [])
      : [],
  );
  const [creating, setCreating] = useState(false);

  // The chosen harness's own model catalog (antigravity/claude-code list
  // their provider models here). Only fetched for harnesses that do not use
  // Workbench's endpoint; native/opencode keep the local roster.
  const cHarnessModels = useHarnessModels(cHarness);

  const applyPresetToCreate = (preset: TomtePreset): void => {
    setSelectedPresetId(preset.id);
    setCName(preset.name);
    setCRole(preset.role);
    setCSoul(preset.soul_md);
    setCAutonomy(preset.autonomy_level);
    setCLoopPreset(preset.loop_preset);
    if (preset.default_schedule?.type === "interval") {
      setCSchedKind("interval");
      setCIntervalMins(
        preset.default_schedule.every_ms
          ? Math.max(1, Math.round(preset.default_schedule.every_ms / 60_000))
          : 60,
      );
      setCWeekdays([]);
    } else if (preset.default_schedule?.type === "fixed_time") {
      setCSchedKind("fixed_time");
      setCTimesOfDay(normalizeTimesOfDay(preset.default_schedule));
      setCWeekdays(preset.default_schedule.weekdays ?? []);
    } else {
      setCSchedKind("none");
      setCWeekdays([]);
    }
  };

  useEffect(() => {
    if (
      availableHarnesses.length > 0 &&
      !availableHarnesses.some((h) => h.id === cHarness)
    ) {
      setCHarness(availableHarnesses[0].id);
    }
  }, [availableHarnesses, cHarness]);

  // Switching harness resets the model (and clears endpoint_id when moving
  // onto a provider-backed harness): a model chosen for another harness never
  // transfers, and external harnesses do not route through a local endpoint.
  const changeCreateHarness = (id: string): void => {
    setCHarness(id);
    if (id !== cHarness) setCModel("");
    if (!harnessUsesEndpoint(id)) setCEndpointId("");
  };

  const createModelOptions = useMemo(
    () =>
      tomteModelOptions(
        cHarness,
        cHarnessModels,
        models,
        liveEndpoints,
        cEndpointId,
        cModel,
      ),
    [cHarness, cHarnessModels, models, liveEndpoints, cEndpointId, cModel],
  );

  const handleCreateSubmit = async (ev: FormEvent): Promise<void> => {
    ev.preventDefault();
    if (!cName.trim() || !cRole.trim() || creating) return;
    setCreating(true);
    setBanner(null);
    try {
      const sched = buildScheduleInput(
        cSchedKind,
        cIntervalMins,
        cTimesOfDay,
        cWeekdays,
      );
      await onCreateTomte({
        name: cName.trim(),
        role: cRole.trim(),
        soul_md: cSoul,
        project_ids: cProjectIds,
        harness: cHarness || "native",
        endpoint_id: harnessUsesEndpoint(cHarness) ? cEndpointId || null : null,
        model: cModel,
        voice: cVoice,
        autonomy_level: cAutonomy,
        loop_preset: cLoopPreset,
        ...(sched ? { schedule: sched } : { schedule: null }),
      });
      onCloseCreate();
    } catch (err) {
      setBanner(errMessage(err));
    } finally {
      setCreating(false);
    }
  };

  // --- Selected Tomte tabs & pending items ---------------------------------

  const heldRecords = useMemo(() => {
    const raw = activeDetail?.held ?? [];
    const list: DecisionRecord[] = [];
    for (const item of raw) {
      const rec = asDecisionRecord(item);
      if (rec) list.push(rec);
    }
    return list;
  }, [activeDetail]);

  const pendingHeld = useMemo(
    () => heldRecords.filter((r) => r.status === "pending"),
    [heldRecords],
  );

  const pendingQuestions: UserQuestion[] = useMemo(
    () =>
      (activeDetail?.questions ?? []).filter((q) => q.status === "pending"),
    [activeDetail],
  );

  // P14 (D43): pending private secret handoff requests from the detail payload
  // (backend #215). secret_requests is always an array server-side.
  const pendingSecrets: SecretRequest[] = useMemo(
    () =>
      (activeDetail?.secret_requests ?? []).filter((s) => s.status === "pending"),
    [activeDetail],
  );

  const needsCount = activeTomte
    ? activeDetail
      ? pendingHeld.length + pendingQuestions.length + pendingSecrets.length
      : (activeTomte.pending_holds ?? 0) + (activeTomte.pending_questions ?? 0)
    : 0;

  // The active sub-tab. Talk is ALWAYS the default — on initial load and on
  // Tomte switch — so Kit can type immediately with zero extra clicks.
  // Optional ?tomteTab=… seed supports direct links and pure-Node tests,
  // mapping legacy ?tomteTab=journal -> "log".
  const seededTab: TomteTab | null = useMemo(() => {
    if (typeof window === "undefined") return null;
    const rawSeed =
      typeof window.location?.search === "string"
        ? new URLSearchParams(window.location.search).get("tomteTab")
        : null;
    const seed = rawSeed === "journal" ? "log" : rawSeed;
    return seed === "talk" ||
      seed === "log" ||
      seed === "needs" ||
      seed === "skills" ||
      seed === "soul"
      ? seed
      : null;
  }, []);
  const [activeTab, setActiveTab] = useState<TomteTab>(
    seededTab ?? "talk",
  );
  const lastTomteIdRef = useRef<string | null>(null);
  const seededRef = useRef(seededTab !== null);

  useEffect(() => {
    const tid = activeTomte?.id ?? null;
    if (tid !== lastTomteIdRef.current) {
      lastTomteIdRef.current = tid;
      if (seededRef.current) {
        // Keep the seeded tab for this mount; drop the seed afterwards.
        seededRef.current = false;
        return;
      }
      setActiveTab("talk");
    }
  }, [activeTomte?.id]);

  const selectTab = (tab: TomteTab): void => {
    if (tab === "talk") {
      pinTalkToBottom();
    }
    // Wave 3C: keep the tapped tab fully visible when the phone tab strip
    // scrolls horizontally (behavior honors prefers-reduced-motion in CSS).
    requestAnimationFrame(() => {
      const strip = document.querySelector<HTMLElement>("[data-tomte-tabs]");
      const btn = strip?.querySelector<HTMLElement>(`[data-tomte-tab="${tab}"]`);
      btn?.scrollIntoView({ behavior: "smooth", block: "nearest", inline: "nearest" });
    });
    setActiveTab(tab);
  };

  // --- Hero actions & Escalation modal -------------------------------------

  const [heroBusy, setHeroBusy] = useState<string | null>(null);
  // UX Simplification: the details/controls tray under the compact hero is
  // collapsed by default so the default view is clean and airy; the ⚙
  // (data-tomte-details-toggle) expands it 1 click away.
  const [heroDetailsOpen, setHeroDetailsOpen] = useState(false);
  const [escalateOpen, setEscalateOpen] = useState(false);
  const [escProjectId, setEscProjectId] = useState("");
  const [escTitle, setEscTitle] = useState("");
  const [escNote, setEscNote] = useState("");
  const [escalating, setEscalating] = useState(false);

  const openEscalateModal = (): void => {
    if (!activeTomte) return;
    const assignedLive = activeTomte.project_ids.find((pid) => {
      const p = projectMap.get(pid);
      return p && !p.archived_at;
    });
    const fallbackProject =
      assignedLive ?? liveProjects[0]?.id ?? projects[0]?.id ?? "";
    setEscProjectId(fallbackProject);
    setEscTitle("");
    setEscNote("");
    setEscalateOpen(true);
  };

  const handleEscalateSubmit = async (ev: FormEvent): Promise<void> => {
    ev.preventDefault();
    if (!activeTomte || !escProjectId || escalating) return;
    setEscalating(true);
    setBanner(null);
    try {
      const resp = await onEscalate(activeTomte.id, {
        project_id: escProjectId,
        ...(escTitle.trim() ? { title: escTitle.trim() } : {}),
        ...(escNote.trim() ? { note: escNote.trim() } : {}),
      });
      setEscalateOpen(false);
      onOpenEscalated(resp);
    } catch (err) {
      setBanner(errMessage(err));
    } finally {
      setEscalating(false);
    }
  };

  const handlePauseToggle = async (): Promise<void> => {
    if (!activeTomte || heroBusy) return;
    setHeroBusy("pause");
    setBanner(null);
    try {
      if (activeTomte.paused) {
        await onWakeTomte(activeTomte.id);
      } else {
        await onPauseTomte(activeTomte.id);
      }
    } catch (err) {
      setBanner(errMessage(err));
    } finally {
      setHeroBusy(null);
    }
  };

  const handleRunNow = async (): Promise<void> => {
    if (!activeTomte || heroBusy) return;
    setHeroBusy("run");
    setBanner(null);
    try {
      await onRunNow(activeTomte.id);
    } catch (err) {
      setBanner(errMessage(err));
    } finally {
      setHeroBusy(null);
    }
  };

  // --- Talk tab state ------------------------------------------------------

  const [talkDraft, setTalkDraft] = useState("");
  const [sendingTalk, setSendingTalk] = useState(false);
  const [stoppingTalk, setStoppingTalk] = useState(false);
  const talkInputRef = useRef<HTMLTextAreaElement | null>(null);

  // Split durable messages into direct Talk vs Autonomous Log.
  const { talk: talkOnly, log: logMsgs } = useMemo(
    () => splitTalk(talkMessages),
    [talkMessages],
  );
  const lastUserMessage = useMemo(() => {
    for (let i = talkMessages.length - 1; i >= 0; i -= 1) {
      if (talkMessages[i].role === "user") return talkMessages[i];
    }
    return null;
  }, [talkMessages]);
  const activeTurnIsOperator =
    lastUserMessage === null
      ? true
      : messageOrigin(lastUserMessage) === "operator";

  // Persisted turns for the Talk & Autonomous Log views (the durable
  // transcript is the reload source; the live ring is the tail).
  const [talkTurns, setTalkTurns] = useState<TurnView[] | null>(null);
  const refreshTalkTurns = async (threadId: string | null): Promise<void> => {
    if (!threadId) {
      setTalkTurns(null);
      return;
    }
    try {
      const resp = await api.listMessages(threadId);
      setTalkTurns(resp.turns);
    } catch {
      // A failed listing stays quiet here; the live card still renders.
      setTalkTurns([]);
    }
  };

  useEffect(() => {
    if ((activeTab !== "talk" && activeTab !== "log") || !talkThreadId) {
      setTalkTurns(null);
      return;
    }
    let cancelled = false;
    void (async () => {
      try {
        const resp = await api.listMessages(talkThreadId);
        if (!cancelled) setTalkTurns(resp.turns);
      } catch {
        if (!cancelled) setTalkTurns([]);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [activeTab, talkThreadId]);

  const talkTurnById = useMemo(() => {
    const map = new Map<string, TurnView>();
    for (const t of talkTurns ?? []) map.set(t.id, t);
    return map;
  }, [talkTurns]);

  const talkToolsByTurn = useMemo(() => {
    const map = new Map<string, ToolLine[]>();
    for (const t of talkTurns ?? []) map.set(t.id, pairToolLines(t));
    return map;
  }, [talkTurns]);

  const talkWorking =
    talkLive.session?.status === "running" ||
    talkLive.session?.status === "stopping" ||
    activeTomte?.mood === "working";

  // Talk drafts persist per Tomte (Stage F), so a half-written thought
  // survives switching Tomtes or tabs. Hydrate on switch; the key is derived
  // from the selected Tomte, never from the textarea contents.
  const talkDraftKey = activeTomte ? `tomte:${activeTomte.id}` : "";

  useEffect(() => {
    setTalkDraft(activeTomte ? loadDraft(`tomte:${activeTomte.id}`) : "");
    setEscalateOpen(false);
    setDeleteArmed(false);
    setSavedFlash(false);
  }, [activeTomte?.id]);

  const updateTalkDraft = (next: string): void => {
    setTalkDraft(next);
    if (talkDraftKey !== "") saveDraft(talkDraftKey, next);
  };

  const lastTalkMessage =
    talkOnly.length > 0 ? talkOnly[talkOnly.length - 1] : null;
  const streamingText = talkLive.transcript.text;
  const liveToolLines = talkLive.transcript.tools;

  const {
    scrollRef: talkScrollRef,
    onScroll: handleTalkScroll,
    pinToBottom: pinTalkToBottom,
  } = useStickToBottom<HTMLDivElement>(
    !isTiled && !createOpen && activeTab === "talk",
    [
      activeTomte?.id,
      talkOnly.length,
      talkTurns,
      lastTalkMessage?.id,
      lastTalkMessage?.text.length,
      streamingText.length,
      liveToolLines,
      talkLive.transcript.thought.length,
      talkLive.transcript.plan.length,
      talkLive.transcript.done !== null,
      talkLive.session !== null,
      talkWorking,
      activeTurnIsOperator,
    ],
    [activeTomte?.id],
  );

  // Zero-click Talk input: switching to a Tomte while on Talk auto-focuses
  // the textarea unless the operator is actively editing another input or a
  // modal dialog is open.
  useEffect(() => {
    if (
      typeof document === "undefined" ||
      isTiled ||
      createOpen ||
      escalateOpen ||
      activeTab !== "talk" ||
      !activeTomte?.thread_id
    ) {
      return;
    }
    const input = talkInputRef.current;
    if (!input || input.disabled) return;
    const activeEl = document.activeElement;
    const inOtherInput =
      activeEl instanceof HTMLElement &&
      activeEl !== input &&
      (activeEl.tagName === "INPUT" ||
        activeEl.tagName === "TEXTAREA" ||
        activeEl.tagName === "SELECT" ||
        activeEl.isContentEditable ||
        activeEl.closest('[role="dialog"]') !== null);
    if (inOtherInput) return;
    input.focus({ preventScroll: true });
  }, [activeTomte?.id, activeTomte?.thread_id, activeTab, isTiled, createOpen, escalateOpen]);

  // Send contract (exact parity with Composer.tsx / sendMode.ts): the
  // keyboard path passes an explicit mode — plain Enter while a turn runs
  // queues (the safe, editable, cancellable path), Alt/Ctrl/Cmd+Enter
  // steers mid-turn, and idle sends ride with mode undefined (a fresh turn).
  // The button and form submit keep a sendingRef guard so holding or
  // double-tapping Enter can never post the same draft twice.
  const sendModeRef = useRef<"steer" | "queue" | undefined>(undefined);
  const sendingRef = useRef(false);

  const submitTalk = async (ev?: FormEvent): Promise<void> => {
    ev?.preventDefault();
    const mode = sendModeRef.current;
    sendModeRef.current = undefined;
    if (
      !activeTomte?.thread_id ||
      !talkDraft.trim() ||
      sendingTalk ||
      sendingRef.current
    ) {
      return;
    }
    const text = talkDraft.trim();
    pinTalkToBottom();
    sendingRef.current = true;
    setSendingTalk(true);
    setBanner(null);
    try {
      await onSendTalk(activeTomte.thread_id, text, undefined, mode);
      setTalkDraft("");
      if (talkDraftKey !== "") clearDraft(talkDraftKey);
      void refreshTalkTurns(activeTomte.thread_id);
    } catch (err) {
      setBanner(errMessage(err));
    } finally {
      sendingRef.current = false;
      setSendingTalk(false);
    }
  };

  // Retry path for terminal turns that never replied (interrupted/stopped/
  // failed): re-send that turn's user prompt through the normal send path.
  const retryTalkMessage = async (threadId: string, text: string): Promise<void> => {
    pinTalkToBottom();
    setSendingTalk(true);
    setBanner(null);
    try {
      await onSendTalk(threadId, text);
      void refreshTalkTurns(threadId);
    } catch (err) {
      setBanner(errMessage(err));
    } finally {
      setSendingTalk(false);
    }
  };

  // Wave 1B: both Tomte composers honor the shared send-key preference
  // (read once into a ref, kept fresh via the preferences subscription —
  // the same pattern as Composer.tsx) through the shared resolveEnterAction
  // helper, so Enter/Mod+Enter semantics never drift from Chat.
  // The send-key preference lives in BOTH a state (so the hint and the
  // aria-labels re-render the moment it changes) and the ref (so the
  // keydown handler reads the latest value without a stale closure).
  const [sendKey, setSendKey] = useState<ComposerSendKey>(() =>
    loadPreferences().sendKey,
  );
  const sendKeyRef = useRef<ComposerSendKey>(sendKey);
  useEffect(
    () =>
      subscribePreferences((prefs) => {
        sendKeyRef.current = prefs.sendKey;
        setSendKey(prefs.sendKey);
      }),
    [],
  );

  // Wave 3A: one hint string for every shell composer (aria-labels and the
  // shell hint row read the same contract).
  const talkSendHint = composerSendHint(sendKey);

  // Wave 3D: exact parity with Composer.tsx — a <textarea> NEVER submits a
  // <form> on Enter, so the keydown handler owns the send path itself
  // (plain Enter sends idle / queues while running, Alt/Ctrl/Cmd+Enter
  // steers while running, Shift+Enter and mid-IME Enter insert a newline).
  // Every branch delegates to the pure talkKeyDownAction helper (exported
  // below for Node-only unit tests).
  const handleTalkKeyDown = (
    ev: KeyboardEvent<HTMLTextAreaElement>,
  ): void => {
    const decision = talkKeyDownAction(
      {
        key: ev.key,
        shiftKey: ev.shiftKey,
        altKey: ev.altKey,
        ctrlKey: ev.ctrlKey,
        metaKey: ev.metaKey,
        isComposing: ev.nativeEvent.isComposing,
      },
      {
        running: sendingTalk || talkWorking,
        sendKey: sendKeyRef.current,
      },
    );
    if (decision === null) return;
    if (decision.submit) {
      ev.preventDefault();
      sendModeRef.current = decision.mode;
      void submitTalk();
    }
    // decision.submit === false (Shift+Enter, mid-IME Enter, or a plain
    // Enter on the "mod-enter" preference) inserts a newline.
  };

  const handleStopTalk = async (): Promise<void> => {
    if (!activeTomte?.thread_id || stoppingTalk) return;
    setStoppingTalk(true);
    setBanner(null);
    try {
      await onStopTalk(activeTomte.thread_id);
    } catch (err) {
      setBanner(errMessage(err));
    } finally {
      setStoppingTalk(false);
    }
  };

  // --- Talk target + live voice wiring ----------------------------------------
  // The App-owned Stage focus selects the Tomte in the app, which retargets
  // talkMessages, the talk thread, and auto-speak; the talk target is simply
  // the selected Tomte (no mode whiplash).
  const talkingTomte: TomteRecord | null = activeTomte;
  const talkingTomteIdRef = useRef<string | null>(null);
  talkingTomteIdRef.current = talkingTomte?.id ?? null;
  const speakingTargetIdRef = useRef<string | null>(null);

  const talkVoice = talkingTomte?.voice ?? "";
  const talkingSpeaking =
    speakingTomte !== null && talkingTomte !== null
      ? speakingTomte === talkingTomte.id
      : speakingTomteId !== null && talkingTomte !== null
        ? speakingTomteId === talkingTomte.id
        : false;

  if (!playerRef.current) {
    playerRef.current = new VoicePlaybackController((next) => {
      if (next) {
        setSpeakingTomte(
          speakingTargetIdRef.current ?? talkingTomteIdRef.current,
        );
      } else {
        speakingTargetIdRef.current = null;
        setSpeakingTomte(null);
      }
    });
  }
  useEffect(() => {
    return () => {
      playerRef.current?.stop();
      playerRef.current?.dispose();
    };
  }, []);

  // Stop any in-flight speech when the talk target changes.
  useEffect(() => {
    playerRef.current?.stop();
    speakingTargetIdRef.current = null;
    setSpeakingTomte(null);
  }, [talkingTomte?.id]);

  // Auto-speak NEW finalized direct-Talk assistant replies only (autonomous
  // round reports stay silent in Autonomous Log). AutoSpeakTracker seeds
  // history once talkMessagesLoaded is true so switching Tomtes never replays
  // older replies while msgs[tid] is still in flight.
  useEffect(() => {
    const tid = talkingTomte?.thread_id;
    if (!tid) {
      autoSpeakTrackerRef.current.reset();
      return;
    }
    const next = autoSpeakTrackerRef.current.observe(
      tid,
      talkMessagesLoaded,
      talkOnly,
      autoSpeak && !talkingSpeaking,
    );
    if (next !== null) {
      speakingTargetIdRef.current = talkingTomte.id;
      void playerRef.current
        ?.speak(next, talkVoice || undefined, { summarize: voiceSummarize })
        .catch((err) => {
          if (err instanceof Error && err.name === "AbortError") return;
          console.warn("[voice] tomte tts playback failed:", err);
          setBanner("TTS playback failed: " + (err instanceof Error ? err.message : String(err)));
        });
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [
    talkOnly,
    talkMessagesLoaded,
    autoSpeak,
    voiceSummarize,
    talkingTomte?.id,
    talkingTomte?.thread_id,
    talkVoice,
  ]);

  const handleSpeakPreview = useCallback(
    (id: string): void => {
      const t = tomtes.find((x) => x.id === id);
      if (!t) return;
      unlockVoicePlayback();
      speakingTargetIdRef.current = id;
      // Always a crisp 1-sentence audition (<100 chars): instant <2s preview
      // on both Orpheus and Kokoro — never the (long) latest patrol report.
      const text = `Hello, I'm ${t.name}, ${t.role}. Ready when you are.`;
      void playerRef.current
        ?.speak(text, t.voice || undefined, { summarize: false })
        .catch((err) => {
          speakingTargetIdRef.current = null;
          setSpeakingTomte(null);
          // Stop/barge-in is not an error: never flash a banner for it.
          if (err instanceof Error && err.name === "AbortError") return;
          setBanner(errMessage(err));
        });
    },
    [tomtes],
  );

  const stopSpeakingNow = useCallback((): void => {
    speakingTargetIdRef.current = null;
    playerRef.current?.stop();
    setSpeakingTomte(null);
  }, []);

  const toggleAutoSpeakPref = useCallback((next: boolean): void => {
    setAutoSpeak(next);
    saveAutoSpeakPreference(next);
    if (!next) {
      playerRef.current?.stop();
      setSpeakingTomte(null);
    }
  }, []);

  const toggleVoiceSummarizePref = useCallback((next: boolean): void => {
    setVoiceSummarize(next);
    saveVoiceSummarizePref(next);
  }, []);

  // --- Inspector voice controls ----------------------------------------------
  // Kit could not find voice options because <VoiceControls /> only lived in
  // the Stage composer. Mount the same controls in the Inspector Talk tab and
  // a compact voice picker + audition button in the hero header, so a single
  // Tomte (Inspector is the default view) gets voice controls immediately.

  // Orpheus voices first, then Kokoro, then anything else alphabetical.
  const sortedVoiceOptions = useMemo(() => {
    const rank = (v: VoiceOption): number => {
      const orpheus = ORPHEUS_VOICE_ORDER.indexOf(v.id);
      if (orpheus >= 0) return orpheus;
      const isOrpheus = (v.engine ?? "").toLowerCase().includes("orpheus");
      if (isOrpheus) return ORPHEUS_VOICE_ORDER.length;
      return ORPHEUS_VOICE_ORDER.length + 1;
    };
    return [...voiceOptions].sort((a, b) => {
      const ra = rank(a);
      const rb = rank(b);
      if (ra !== rb) return ra - rb;
      return a.id.localeCompare(b.id);
    });
  }, [voiceOptions]);

  const inspectorVoiceControls = useMemo(() => {
    const voiceThreadId = talkingTomte?.thread_id ?? activeTomte?.thread_id;
    return (
      <VoiceControls
        voice={talkVoice || undefined}
        voices={sortedVoiceOptions}
        onChangeVoice={
          activeTomte ? (v) => void onUpdateTomte(activeTomte.id, { voice: v }) : undefined
        }
        onTranscript={(text) => {
          updateTalkDraft(talkDraft === "" ? text : `${talkDraft} ${text}`);
        }}
        onSendUtterance={
          voiceThreadId
            ? (text) => {
                pinTalkToBottom();
                void (async () => {
                  try {
                    // Wave 2B: a live-call utterance flags the turn so the
                    // model answers briefly; typed draft sends do not.
                    await onSendTalk(voiceThreadId, text, true);
                  } catch (err) {
                    setBanner(errMessage(err));
                  }
                })();
              }
            : undefined
        }
        autoSpeak={autoSpeak}
        onToggleAutoSpeak={toggleAutoSpeakPref}
        summarize={voiceSummarize}
        onToggleSummarize={toggleVoiceSummarizePref}
        speaking={talkingSpeaking}
        onStopSpeaking={stopSpeakingNow}
        disabled={!voiceThreadId}
        onError={(msg) => setBanner(msg)}
      />
    );
  },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [
      talkVoice,
      sortedVoiceOptions,
      talkingTomte,
      activeTomte,
      onUpdateTomte,
      talkDraft,
      onSendTalk,
      autoSpeak,
      toggleAutoSpeakPref,
      voiceSummarize,
      toggleVoiceSummarizePref,
      talkingSpeaking,
      stopSpeakingNow,
    ],
  );

  // --- Stage tile data --------------------------------------------------------
  const stageTiles: TomteStageTileData[] = useMemo(() => {
    const tiles: TomteStageTileData[] = [];
    for (const id of stage.stageIds) {
      const t = tomtes.find((x) => x.id === id);
      if (!t) continue;
      const heldList = (heldByThread[t.thread_id] ?? []).filter(
        (r) => r.status === "pending",
      );
      let recent: Array<{ id: string; role: string; text: string; kind?: string }> = [];
      if (talkingTomte !== null && t.id === talkingTomte.id) {
        recent = buildTomteTilePreview(talkMessages, 12);
      } else {
        recent = previewsByThread[t.thread_id] ?? [];
      }
      tiles.push({
        id: t.id,
        name: t.name,
        role: t.role,
        mood: serverMoodToTomteMood(t.mood),
        model: t.model,
        voice: t.voice || undefined,
        paused: t.paused,
        evidenceChip: t.evidence_chip || undefined,
        blurb: t.role,
        running:
          runningByThread[t.thread_id] === true || t.mood === "working",
        speaking:
          speakingTomte === t.id || speakingTomteId === t.id,
        pendingHolds: heldList.map((r) => ({
          id: r.id,
          summary: r.reason || r.rule || r.tool,
          toolName: r.tool,
        })),
        pendingQuestionsCount: questionCountsByThread[t.thread_id] ?? 0,
        recentMessages: recent,
      });
    }
    return tiles;
  }, [
    stage.stageIds,
    tomtes,
    heldByThread,
    runningByThread,
    questionCountsByThread,
    previewsByThread,
    talkingTomte,
    talkMessages,
    speakingTomte,
    speakingTomteId,
  ]);

  const stageGridProps: Omit<TomteStageGridProps, "tiles"> = {
    focusedId: stage.focusedId,
    zoomedId: stage.zoomedId,
    autoFocus: stage.autoFocus,
    flashId: stageFlashId,
    voiceAvailable,
    onFocus: focusStageTile,
    onRemove: removeStageTomte,
    onToggleZoom: toggleZoomStage,
    onToggleAutoFocus: toggleStageAutoFocus,
    onDropTomte: addStageTomte,
    onRunNow: (id) => {
      void Promise.resolve(onRunNow(id)).catch((err) =>
        setBanner(errMessage(err)),
      );
    },
    onTogglePause: (id) => {
      const t = tomtes.find((x) => x.id === id);
      if (!t) return;
      void Promise.resolve(
        t.paused ? onWakeTomte(id) : onPauseTomte(id),
      ).catch((err) => setBanner(errMessage(err)));
    },
    onOpenDetail: openTomteDetail,
    onSpeakPreview: handleSpeakPreview,
    onReorder: onReorderStage,
    onStageDragRef: stageDragRef,
    onOpenMobileRail,
    onExitGrid: onExitStageGrid,
    onApproveHold: (tomteId, holdId) => {
      const t = tomtes.find((x) => x.id === tomteId);
      if (!t?.thread_id) return;
      void Promise.resolve(
        onDecideHeld(t.thread_id, holdId, "approve"),
      ).catch((err) => setBanner(errMessage(err)));
    },
    onDenyHold: (tomteId, holdId) => {
      const t = tomtes.find((x) => x.id === tomteId);
      if (!t?.thread_id) return;
      void Promise.resolve(
        onDecideHeld(t.thread_id, holdId, "reject"),
      ).catch((err) => setBanner(errMessage(err)));
    },
  };

  // --- Soul & Schedule editor state ----------------------------------------

  const [eName, setEName] = useState("");
  const [eRole, setERole] = useState("");
  const [eSoul, setESoul] = useState("");
  const [eProjectIds, setEProjectIds] = useState<string[]>([]);
  const [eHarness, setEHarness] = useState("native");
  const [eEndpointId, setEEndpointId] = useState("");
  const [eModel, setEModel] = useState("");
  // The editor's harness model catalog (null when endpoint-based).
  const eHarnessModels = useHarnessModels(eHarness);
  const activeHarnessModels = useHarnessModels(activeTomte?.harness || "native");
  const [eAutonomy, setEAutonomy] = useState<TomteAutonomy>("ask_first");
  const [eLoopPreset, setELoopPreset] = useState("");
  const [eSchedKind, setESchedKind] = useState<ScheduleFormKind>("none");
  const [eIntervalMins, setEIntervalMins] = useState<number>(60);
  const [eTimesOfDay, setETimesOfDay] = useState<string[]>(["06:00"]);
  const [eWeekdays, setEWeekdays] = useState<number[]>([]);
  const [eSchedTouched, setESchedTouched] = useState(false);
  const [savingSoul, setSavingSoul] = useState(false);
  const [savedFlash, setSavedFlash] = useState(false);
  const [deleteArmed, setDeleteArmed] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const syncedTomteKeyRef = useRef<string>("");

  useEffect(() => {
    if (!activeTomte) {
      syncedTomteKeyRef.current = "";
      return;
    }
    const key = `${activeTomte.id}:${activeTomte.updated_at}`;
    if (syncedTomteKeyRef.current === key) return;
    syncedTomteKeyRef.current = key;
    setEName(activeTomte.name);
    setERole(activeTomte.role);
    setESoul(activeTomte.soul_md);
    setEProjectIds([...(activeTomte.project_ids ?? [])]);
    setEHarness(activeTomte.harness || "native");
    setEEndpointId(activeTomte.endpoint_id ?? "");
    setEModel(activeTomte.model ?? "");
    setEAutonomy(activeTomte.autonomy_level);
    setELoopPreset(activeTomte.loop_preset ?? "");
    const parsedSched = parseScheduleSummary(activeTomte.schedule_summary);
    setESchedKind(parsedSched.kind);
    setEIntervalMins(parsedSched.intervalMinutes);
    setETimesOfDay(parsedSched.timesOfDay);
    setEWeekdays(parsedSched.weekdays);
    setESchedTouched(false);
    setDeleteArmed(false);
  }, [activeTomte]);

  // --- Voice selector (Soul & Schedule) ---------------------------------------
  const [eVoice, setEVoice] = useState("");
  useEffect(() => {
    setEVoice(activeTomte?.voice ?? "");
  }, [activeTomte]);

  const editModelOptions = useMemo(
    () =>
      tomteModelOptions(
        eHarness,
        eHarnessModels,
        models,
        liveEndpoints,
        eEndpointId,
        eModel,
      ),
    [eHarness, eHarnessModels, models, liveEndpoints, eEndpointId, eModel],
  );

  // --- Quick model roster switcher (Hero meta bar) --------------------------

  const heroModelOptions = useMemo(
    () =>
      activeTomte
        ? tomteModelOptions(
            activeTomte.harness || "native",
            activeHarnessModels,
            models,
            liveEndpoints,
            activeTomte.endpoint_id ?? "",
            activeTomte.model,
          )
        : [],
    [activeTomte, activeHarnessModels, models, liveEndpoints],
  );

  const [modelSwitching, setModelSwitching] = useState(false);

  const handleQuickModelSwitch = async (nextModel: string): Promise<void> => {
    if (!activeTomte || modelSwitching) return;
    if (nextModel === (activeTomte.model ?? "")) return;
    setModelSwitching(true);
    setBanner(null);
    setSavedFlash(false);
    try {
      const upd = resolveQuickModelUpdate(
        nextModel,
        liveEndpoints,
        harnessUsesEndpoint(activeTomte.harness || "native"),
      );
      await onUpdateTomte(activeTomte.id, upd);
      // Keep the Soul & Schedule form state in sync with the new pick.
      setEModel(nextModel);
      if (typeof upd.endpoint_id === "string") setEEndpointId(upd.endpoint_id);
    } catch (err) {
      setBanner(errMessage(err));
    } finally {
      setModelSwitching(false);
    }
  };

  const handleSaveSoul = async (ev: FormEvent): Promise<void> => {
    ev.preventDefault();
    if (!activeTomte || !eName.trim() || !eRole.trim() || savingSoul) return;
    setSavingSoul(true);
    setBanner(null);
    setSavedFlash(false);
    try {
      const req: UpdateTomteRequest = {
        name: eName.trim(),
        role: eRole.trim(),
        soul_md: eSoul,
        project_ids: eProjectIds,
        harness: eHarness || "native",
        endpoint_id: harnessUsesEndpoint(eHarness, availableHarnesses)
          ? eEndpointId || null
          : null,
        model: eModel,
        voice: eVoice.trim(),
        autonomy_level: eAutonomy,
        loop_preset: eLoopPreset,
      };
      if (eSchedTouched) {
        req.schedule = buildScheduleInput(
          eSchedKind,
          eIntervalMins,
          eTimesOfDay,
          eWeekdays,
        );
      }
      await onUpdateTomte(activeTomte.id, req);
      setESchedTouched(false);
      setSavedFlash(true);
    } catch (err) {
      setBanner(errMessage(err));
    } finally {
      setSavingSoul(false);
    }
  };

  const handleDelete = async (): Promise<void> => {
    if (!activeTomte || deleting) return;
    setDeleting(true);
    setBanner(null);
    try {
      await onDeleteTomte(activeTomte.id);
      setDeleteArmed(false);
    } catch (err) {
      setBanner(errMessage(err));
    } finally {
      setDeleting(false);
    }
  };

  // --- Shared toggle helpers -----------------------------------------------

  const toggleProject = (
    list: string[],
    setList: (next: string[]) => void,
    projectId: string,
  ): void => {
    if (list.includes(projectId)) {
      setList(list.filter((id) => id !== projectId));
    } else {
      setList([...list, projectId]);
    }
  };

  const toggleWeekday = (
    list: number[],
    setList: (next: number[]) => void,
    day: number,
  ): void => {
    if (list.includes(day)) {
      setList(list.filter((d) => d !== day));
    } else {
      setList([...list, day].sort((a, b) => a - b));
    }
  };

  // --- Render: Tiled Mode (full-bleed Stage Grid + docked Talk composer) ---
  // Evaluated BEFORE showCreate / !activeTomte so reloads in tiled mode
  // never flash "Select a Tomte" or the Create form while tomtes hydrate.
  if (isTiled && !createOpen) {
    const focusedStageIndex =
      talkingTomte !== null ? stage.stageIds.indexOf(talkingTomte.id) : -1;
    const focusedSlot = focusedStageIndex >= 0 ? focusedStageIndex + 1 : null;
    const stageComposer =
      talkingTomte !== null ? (
        <>
          <div className="tsg-composer-head" data-tomte-stage-composer-head>
            <span>Talking to →</span>
            {focusedSlot !== null && (
              <span className="tsg-composer-slot">#{focusedSlot}</span>
            )}
            <span className="tsg-composer-target">{talkingTomte.name}</span>
          </div>
          <ComposerShell
            variant="compact"
            formClassName="tsg-composer-form"
            formProps={{
              onSubmit: (ev) => void submitTalk(ev),
            }}
            textarea={
              <textarea
                className="input tsg-composer-input"
                data-tomte-stage-talk-input
                rows={2}
                value={talkDraft}
                disabled={!talkingTomte.thread_id || sendingTalk}
                aria-label={`Message ${talkingTomte.name} (${talkSendHint})`}
                placeholder={
                  talkingTomte.thread_id
                    ? `Message ${talkingTomte.name}…`
                    : "Thread initializes on first run…"
                }
                onChange={(ev) => updateTalkDraft(ev.target.value)}
                onKeyDown={handleTalkKeyDown}
              />
            }
            voice={inspectorVoiceControls}
            hint={talkSendHint}
            actions={
              <>
                {talkWorking && talkingTomte.thread_id && (
                  <button
                    type="button"
                    className="btn btn-stop"
                    data-tomte-stage-talk-stop
                    disabled={stoppingTalk}
                    onClick={() => void handleStopTalk()}
                    title="Stop running turn"
                  >
                    <StopIcon />
                    <span>{stoppingTalk ? "Stopping…" : "Stop"}</span>
                  </button>
                )}
                <button
                  type="submit"
                  className="btn btn-primary"
                  data-tomte-stage-talk-send
                  disabled={
                    !talkingTomte.thread_id ||
                    sendingTalk ||
                    talkDraft.trim() === ""
                  }
                  // No onClick on purpose: the form's onSubmit (formProps
                  // above) is the one and only send trigger, so Enter-to-send
                  // and the button can never double-fire. While a turn runs
                  // the primary action queues (Composer.tsx parity).
                >
                  <ArrowUpIcon />
                  <span>
                    {sendingTalk
                      ? "Sending…"
                      : talkWorking
                        ? "Queue"
                        : "Send"}
                  </span>
                </button>
              </>
            }
          />
        </>
      ) : null;

    return (
      <div
        className="tomte-workspace is-tiled"
        data-tomte-workspace={stage.focusedId ?? activeTomte?.id ?? ""}
      >
        {banner && (
          <div className="banner" role="alert">
            <span className="banner-text">{banner}</span>
            <button
              type="button"
              className="banner-x"
              aria-label="Dismiss error"
              onClick={() => setBanner(null)}
            >
              <CloseIcon />
            </button>
          </div>
        )}
        <div className="tomte-stage-view" data-tomte-stage-view>
          <TomteStageGrid
            tiles={stageTiles}
            {...stageGridProps}
            composer={stageComposer}
          />
        </div>
      </div>
    );
  }

  // --- Render: Create Tomte Flow -------------------------------------------

  const showCreate = createOpen || (tomtesLoaded && tomtes.length === 0);

  if (showCreate) {
    return (
      <div className="tomte-workspace" data-tomte-create>
        <div className="tomte-workspace-inner">
          {banner && (
            <div className="banner" role="alert">
              <span className="banner-text">{banner}</span>
              <button
                type="button"
                className="banner-x"
                aria-label="Dismiss error"
                onClick={() => setBanner(null)}
              >
                <CloseIcon />
              </button>
            </div>
          )}

          <div className="tomte-form-card">
            <div className="tomte-form-head">
              <div>
                <h2 className="tomte-form-title">
                  {tomtes.length === 0
                    ? "Summon your first Tomte"
                    : "New Tomte"}
                </h2>
                <div className="meta">
                  Standing autonomous agents with a soul document, schedule, and
                  policy-gated autonomy.
                </div>
              </div>
              {tomtes.length > 0 && (
                <button
                  type="button"
                  className="btn btn-quiet"
                  onClick={onCloseCreate}
                >
                  Cancel
                </button>
              )}
            </div>

            <div className="field">
              <span className="label">Presets</span>
              <div className="tomte-preset-grid">
                {TOMTE_PRESETS.map((preset) => {
                  const selected = selectedPresetId === preset.id;
                  return (
                    <button
                      key={preset.id}
                      type="button"
                      className={
                        "tomte-preset-card" + (selected ? " selected" : "")
                      }
                      data-tomte-preset={preset.id}
                      onClick={() => applyPresetToCreate(preset)}
                    >
                      <span className="tomte-preset-name">{preset.label}</span>
                      <span className="tomte-preset-desc">
                        {preset.description}
                      </span>
                        <span className="tomte-preset-tags">
                          <span className="chip">
                            {autonomyLabel(preset.autonomy_level)}
                          </span>
                          <span className="chip">
                            {loopPresetLabel(preset.loop_preset)}
                          </span>
                        <span className="chip">
                          {formatPresetSchedule(preset.default_schedule)}
                        </span>
                      </span>
                    </button>
                  );
                })}
              </div>
            </div>

            <form
              className="form"
              onSubmit={(ev) => void handleCreateSubmit(ev)}
            >
              <div className="tomte-form-grid">
                <div className="field">
                  <label className="label" htmlFor="tomte-create-name">
                    Name
                  </label>
                  <input
                    id="tomte-create-name"
                    type="text"
                    className="input"
                    data-tomte-create-name
                    value={cName}
                    onChange={(ev) => setCName(ev.target.value)}
                    placeholder="e.g. Nisse"
                    required
                  />
                </div>

                <div className="field">
                  <label className="label" htmlFor="tomte-create-role">
                    Role
                  </label>
                  <input
                    id="tomte-create-role"
                    type="text"
                    className="input"
                    data-tomte-create-role
                    value={cRole}
                    onChange={(ev) => setCRole(ev.target.value)}
                    placeholder="e.g. Morning Farmhand"
                    required
                  />
                </div>

                <div className="field">
                  <label className="label" htmlFor="tomte-create-harness">
                    Harness
                  </label>
                  <select
                    id="tomte-create-harness"
                    className="input"
                    value={cHarness}
                    onChange={(ev) => changeCreateHarness(ev.target.value)}
                  >
                    {availableHarnesses.length === 0 ? (
                      <option value="native">native</option>
                    ) : (
                      availableHarnesses.map((h) => (
                        <option key={h.id} value={h.id}>
                          {h.name || h.id}
                        </option>
                      ))
                    )}
                  </select>
                </div>

                {/* The endpoint only routes harnesses that run through
                    Workbench's LiteLLM; antigravity/claude-code talk to
                    their own provider API. */}
                {harnessUsesEndpoint(cHarness, availableHarnesses) && (
                  <div className="field">
                    <label className="label" htmlFor="tomte-create-endpoint">
                      Endpoint
                    </label>
                    <select
                      id="tomte-create-endpoint"
                      className="input"
                      value={cEndpointId}
                      onChange={(ev) => setCEndpointId(ev.target.value)}
                    >
                      <option value="">Server default</option>
                      {liveEndpoints.map((ep) => (
                        <option key={ep.id} value={ep.id}>
                          {ep.name}
                        </option>
                      ))}
                    </select>
                  </div>
                )}

                <div className="field">
                  <label className="label" htmlFor="tomte-create-model">
                    Model
                  </label>
                  <select
                    id="tomte-create-model"
                    className="input"
                    value={cModel}
                    onChange={(ev) => setCModel(ev.target.value)}
                  >
                    <option value="">
                      {harnessUsesEndpoint(cHarness, availableHarnesses)
                        ? defaultModel
                          ? `Default (${defaultModel})`
                          : "Server default"
                        : `${availableHarnesses.find((h) => h.id === cHarness)?.name || cHarness} default`}
                    </option>
                    {createModelOptions.map((m) => (
                      <option key={m} value={m}>
                        {m}
                      </option>
                    ))}
                  </select>
                </div>

                <div className="field">
                  <label className="label" htmlFor="tomte-create-voice">
                    Voice
                  </label>
                  <select
                    id="tomte-create-voice"
                    className="input"
                    data-tomte-create-voice
                    value={cVoice}
                    disabled={!voiceAvailable && voiceOptions.length === 0}
                    title={
                      !voiceAvailable && voiceOptions.length === 0
                        ? "Voice server offline (the voice server:8100)"
                        : undefined
                    }
                    onChange={(ev) => setCVoice(ev.target.value)}
                  >
                    <option value="">
                      Server default ({voiceOptions[0]?.id ?? "tara"})
                    </option>
                    {sortedVoiceOptions.map((v) => (
                      <option key={v.id} value={v.id}>
                        {v.label}
                        {v.engine ? ` (${v.engine})` : ""}
                      </option>
                    ))}
                  </select>
                </div>

                <div className="field">
                  <label className="label" htmlFor="tomte-create-loop">
                    Loop Preset
                  </label>
                  <select
                    id="tomte-create-loop"
                    className="input"
                    value={cLoopPreset}
                    onChange={(ev) => setCLoopPreset(ev.target.value)}
                  >
                    {LOOP_PRESET_OPTIONS.map((opt) => (
                      <option key={opt.value} value={opt.value}>
                        {opt.label}
                      </option>
                    ))}
                  </select>
                </div>

                <div className="field tomte-field-full">
                  <span className="label">Project Scope</span>
                  {liveProjects.length === 0 ? (
                    <div className="meta">
                      No active projects yet. You can bind projects later in
                      Soul &amp; Schedule.
                    </div>
                  ) : (
                    <div className="tomte-project-checks">
                      {liveProjects.map((p) => {
                        const checked = cProjectIds.includes(p.id);
                        return (
                          <label
                            key={p.id}
                            className={
                              "tomte-check-label" +
                              (checked ? " checked" : "")
                            }
                          >
                            <input
                              type="checkbox"
                              checked={checked}
                              onChange={() =>
                                toggleProject(cProjectIds, setCProjectIds, p.id)
                              }
                            />
                            <span>{projectDisplayName(p)}</span>
                          </label>
                        );
                      })}
                    </div>
                  )}
                </div>

                <div className="field tomte-field-full">
                  <label className="label" htmlFor="tomte-create-autonomy">
                    Autonomy Level
                  </label>
                  <select
                    id="tomte-create-autonomy"
                    className="input"
                    value={cAutonomy}
                    onChange={(ev) =>
                      setCAutonomy(ev.target.value as TomteAutonomy)
                    }
                  >
                    {AUTONOMY_OPTIONS.map((opt) => (
                      <option key={opt.value} value={opt.value}>
                        {opt.label} — {opt.hint}
                      </option>
                    ))}
                  </select>
                  <div className="tomte-autonomy-note">
                    Elevated system actions always require your explicit
                    confirmation, at every autonomy level.
                  </div>
                </div>

                <div className="field tomte-field-full">
                  <label className="label" htmlFor="tomte-create-sched">
                    Schedule (optional)
                  </label>
                  <div className="tomte-schedule-row">
                    <select
                      id="tomte-create-sched"
                      className="input"
                      value={cSchedKind}
                      onChange={(ev) =>
                        setCSchedKind(ev.target.value as ScheduleFormKind)
                      }
                    >
                      <option value="none">None (manual runs only)</option>
                      <option value="interval">Every N minutes</option>
                      <option value="fixed_time">Daily at HH:MM</option>
                    </select>
                    {cSchedKind === "interval" && (
                      <>
                        <input
                          type="number"
                          min={1}
                          className="input tomte-schedule-num"
                          value={cIntervalMins}
                          onChange={(ev) =>
                            setCIntervalMins(Number(ev.target.value))
                          }
                          aria-label="Interval minutes"
                        />
                        <span className="meta">minutes</span>
                      </>
                    )}
                    {cSchedKind === "fixed_time" && (
                      <div className="tomte-times-row">
                        {cTimesOfDay.map((t, idx) => (
                          <span key={idx} className="tomte-time-entry">
                            <input
                              type="time"
                              className="input"
                              value={t}
                              onChange={(ev) => {
                                const next = [...cTimesOfDay];
                                next[idx] = ev.target.value;
                                setCTimesOfDay(next);
                              }}
                              aria-label={`Daily run time ${idx + 1}`}
                            />
                            {cTimesOfDay.length > 1 && (
                              <button
                                type="button"
                                className="btn-mini"
                                aria-label={`Remove time ${idx + 1}`}
                                onClick={() =>
                                  setCTimesOfDay(
                                    cTimesOfDay.filter((_, i) => i !== idx),
                                  )
                                }
                              >
                                ×
                              </button>
                            )}
                          </span>
                        ))}
                        {cTimesOfDay.length < MAX_TIMES_OF_DAY && (
                          <button
                            type="button"
                            className="btn-mini"
                            data-tomte-add-time="create"
                            onClick={() =>
                              setCTimesOfDay([...cTimesOfDay, "06:00"])
                            }
                          >
                            + Add time
                          </button>
                        )}
                      </div>
                    )}
                  </div>
                  {cSchedKind === "fixed_time" && (
                    <div className="tomte-weekday-row">
                      {WEEKDAYS.map((label, idx) => (
                        <button
                          key={label}
                          type="button"
                          className={
                            "btn-mini " +
                            (cWeekdays.includes(idx) ? "btn-mini-accent" : "")
                          }
                          onClick={() =>
                            toggleWeekday(cWeekdays, setCWeekdays, idx)
                          }
                        >
                          {label}
                        </button>
                      ))}
                      <span className="meta">
                        (leave unselected for every day)
                      </span>
                    </div>
                  )}
                </div>

                <div className="field tomte-field-full">
                  <label className="label" htmlFor="tomte-create-soul">
                    Instructions &amp; personality
                  </label>
                  <textarea
                    id="tomte-create-soul"
                    className="input mono tomte-soul-textarea"
                    rows={8}
                    value={cSoul}
                    onChange={(ev) => setCSoul(ev.target.value)}
                    placeholder="Instructions, gates, and reporting rules for this tomte..."
                  />
                </div>
              </div>

              {/* Plain-English execution summary (P2 #17): exactly what this
                  Tomte will do — when it runs, over which projects, and how
                  autonomously — directly above the Create button. */}
              <div
                className="tomte-exec-summary"
                data-tomte-exec-summary
              >
                {formatExecutionSummary({
                  scheduleKind: cSchedKind,
                  intervalMins: cIntervalMins,
                  timesOfDay: cTimesOfDay,
                  weekdays: cWeekdays,
                  projectCount: cProjectIds.length,
                  autonomy: cAutonomy,
                })}
              </div>

              <div className="btn-row">
                {tomtes.length > 0 && (
                  <button
                    type="button"
                    className="btn btn-quiet"
                    onClick={onCloseCreate}
                  >
                    Cancel
                  </button>
                )}
                <button
                  type="submit"
                  className="btn btn-primary"
                  data-tomte-create-submit
                  disabled={creating || !cName.trim() || !cRole.trim()}
                >
                  {creating ? "Creating…" : "Create Tomte"}
                </button>
              </div>
            </form>
          </div>
        </div>
      </div>
    );
  }

  // --- Render: No Tomte Selected -------------------------------------------

  if (!activeTomte) {
    if (!tomtesLoaded) {
      return <div className="tomte-workspace" data-tomte-loading />;
    }
    return (
      <div className="tomte-workspace">
        <div className="empty">
          <div className="empty-title">Select a Tomte</div>
          <div className="empty-sub">
            Choose a tomte from the roster to inspect pending approvals,
            journal rounds, or talk directly.
          </div>
          <div className="empty-actions">
            <button
              type="button"
              className="btn btn-primary"
              onClick={onOpenCreate}
            >
              + New Tomte
            </button>
          </div>
        </div>
      </div>
    );
  }

  // --- Render: Active Tomte Workspace --------------------------------------

  const autonomousJournalEntries = (activeDetail?.journal ?? []).filter(
    (entry) => entry.kind !== "turn" || journalEntryOrigin(entry) !== "operator",
  );
  const logMsgsByTurn = new Map<string, MessageView[]>();
  for (const m of logMsgs) {
    const arr = logMsgsByTurn.get(m.turn_id) ?? [];
    arr.push(m);
    logMsgsByTurn.set(m.turn_id, arr);
  }
  const lastStoredAssistant = [...talkMessages]
    .reverse()
    .find((m) => m.role === "assistant");
  const showLiveBlock =
    talkLive.session !== null ||
    talkLive.transcript.thought !== "" ||
    talkLive.transcript.tools.length > 0 ||
    talkLive.transcript.plan.length > 0 ||
    talkLive.transcript.done !== null ||
    (talkLive.transcript.text !== "" &&
      (talkWorking ||
        lastStoredAssistant?.text !== talkLive.transcript.text));
  const showTalkLiveBlock = showLiveBlock && activeTurnIsOperator;
  const showLogLiveBlock = showLiveBlock && !activeTurnIsOperator;

  const holdCount = activeDetail
    ? pendingHeld.length
    : (activeTomte.pending_holds ?? 0);
  const questionCount = activeDetail
    ? pendingQuestions.length
    : (activeTomte.pending_questions ?? 0);
  const needsBannerParts: string[] = [];
  if (holdCount > 0) needsBannerParts.push(`${holdCount} held`);
  if (questionCount > 0) {
    needsBannerParts.push(
      `${questionCount} ${questionCount === 1 ? "question" : "questions"}`,
    );
  }
  if (pendingSecrets.length > 0) {
    needsBannerParts.push(
      `${pendingSecrets.length} secret${pendingSecrets.length === 1 ? "" : "s"}`,
    );
  }
  const needsBannerLabel =
    needsBannerParts.length > 0
      ? `${needsBannerParts.join(" · ")} — Review`
      : `${needsCount} waiting — Review`;

  // Shared renderer for the pending held decisions + questions: the Needs
  // You tab AND the inline Talk approvals strip render the exact same cards
  // wired to the exact same callbacks, so Approve/Deny/Answer behave
  // identically wherever Kit finds them (and the detail refresh makes the
  // resolved card disappear right away).
  const renderNeedsItems = (): ReactNode => (
    <>
      {pendingHeld.map((rec) => (
        <HeldCardView
          key={rec.id}
          rec={rec}
          onDecide={async (decisionId, body) => {
            try {
              await onDecideHeld(
                activeTomte.thread_id,
                decisionId,
                body.verdict,
                body.reason,
                body.modified_args,
              );
              return true;
            } catch (err) {
              setBanner(errMessage(err));
              return false;
            }
          }}
          onError={(msg) => setBanner(msg)}
        />
      ))}

      {pendingQuestions.map((q) => (
        <QuestionCard
          key={q.id}
          question={q}
          onRespond={async (qId, answers) => {
            const normalized: Record<string, string[]> = {};
            for (const [k, v] of Object.entries(answers)) {
              normalized[k] = Array.isArray(v) ? v : [v];
            }
            await onAnswerQuestion(
              activeTomte.thread_id,
              qId,
              normalized,
            );
          }}
          onCancel={async (qId, reason) => {
            await api.cancelQuestion(activeTomte.thread_id, qId, reason);
            await onRefreshTomte(activeTomte.id);
          }}
          onError={(msg) => setBanner(msg)}
        />
      ))}

      {pendingSecrets.map((sr) => (
        <SecretRequestCard
          key={sr.id}
          req={sr}
          onSubmit={async (reqId, value) => {
            await api.submitSecretRequest(
              activeTomte.thread_id,
              reqId,
              value,
            );
            await onRefreshTomte(activeTomte.id);
          }}
          onCancel={async (reqId, reason) => {
            await api.cancelSecretRequest(
              activeTomte.thread_id,
              reqId,
              reason,
            );
            await onRefreshTomte(activeTomte.id);
          }}
          onError={(msg) => setBanner(msg)}
        />
      ))}
    </>
  );

  const renderTranscript = (messages: MessageView[]): ReactNode => {
    // Persisted turns render their folds once, on their first assistant message.
    const seenTurns = new Set<string>();
    const lastAssistantIndex = (() => {
      for (let i = messages.length - 1; i >= 0; i -= 1) {
        if (messages[i].role === "assistant") return i;
      }
      return -1;
    })();
    // Terminal turns with no assistant reply attach their folds + honest
    // notice right after their last user message.
    const noReplyByMsg = new Map<string, { turn: TurnView; tools: ReturnType<typeof pairToolLines> }>();
    for (const [turnId, msg] of collectNoReplyTurns(messages, talkTurnById)) {
      const turn = talkTurnById.get(turnId)!;
      noReplyByMsg.set(msg.id, {
        turn,
        tools: talkToolsByTurn.get(turnId) ?? [],
      });
    }
    const noReplyBlock = (m: MessageView): ReactNode | null => {
      const hit = noReplyByMsg.get(m.id);
      if (hit === undefined) return null;
      const canRetry =
        !talkWorking &&
        m.text.trim() !== "" &&
        talkThreadId !== null &&
        !sendingTalk;
      return (
        <TomteTalkTurn
          turn={hit.turn}
          tools={hit.tools}
          thought={mergeThoughtText(hit.turn.thought ?? "", [])}
          noReply={true}
          onRetry={
            canRetry
              ? () => {
                  void retryTalkMessage(talkThreadId!, m.text);
                }
              : null
          }
        >
          <span />
        </TomteTalkTurn>
      );
    };
    return messages.map((m, idx) => {
      if (m.role === "user") {
        // Automated wakes (round prompts, subagent/PR wakes) render as a
        // quiet 1-line WakeFold — never as a user box.
        const wake = detectWake(m.text, m.origin);
        const block = noReplyBlock(m);
        if (wake !== null) {
          return (
            <Fragment key={m.id}>
              <div data-msg-role="wake" data-wake-kind={wake.kind}>
                <WakeFold text={m.text} origin={m.origin} />
              </div>
              {block}
            </Fragment>
          );
        }
        return (
          <Fragment key={m.id}>
            <div className="msg msg-user">
              <div className="msg-text">{m.text}</div>
            </div>
            {block}
          </Fragment>
        );
      }
      const turn = talkTurnById.get(m.turn_id) ?? null;
      const tools =
        turn !== null ? (talkToolsByTurn.get(turn.id) ?? []) : [];
      const split = splitThinkBlocks(m.text);
      const thought = mergeThoughtText(turn?.thought ?? "", split.thoughts);
      const firstOfTurn = !seenTurns.has(m.turn_id);
      seenTurns.add(m.turn_id);
      return (
        <TomteTalkTurn
          key={m.id}
          turn={firstOfTurn ? turn : null}
          tools={tools}
          thought={thought}
        >
          <AssistantReplyText
            text={split.body}
            isLatestTurn={idx === lastAssistantIndex}
            className="msg-assistant md"
          />
        </TomteTalkTurn>
      );
    });
  };

  const renderTomteInspector = (): React.ReactElement => (
    <div className="tomte-workspace" data-tomte-workspace={activeTomte.id}>
      <div className="tomte-workspace-inner">
          {banner && (
            <div className="banner" role="alert">
              <span className="banner-text">{banner}</span>
              <button
                type="button"
                className="banner-x"
                aria-label="Dismiss error"
                onClick={() => setBanner(null)}
              >
                <CloseIcon />
              </button>
            </div>
          )}

          {/* Single-Tomte mode: a rail-card drag or "+" pairs the selected
              Tomte with another into the full-bleed grid (Projects autotile
              parity) — no Stage grid is wedged into the inspector itself. */}

          {/* Hero Tomte Card */}
          <section
            className="tomte-hero"
            data-tomte-hero
            data-tomte-mood={activeTomte.mood}
          >
            <div className="tomte-hero-figure">
              <Tomte
                mood={serverMoodToTomteMood(activeTomte.mood)}
                chip={activeTomte.evidence_chip}
                size={68}
                identityId={activeTomte.id}
                speaking={
                  speakingTomte !== null
                    ? speakingTomte === activeTomte.id
                    : speakingTomteId === activeTomte.id
                }
              />
            </div>

            <div className="tomte-hero-body">
              {/* Compact calm band: identity + mood (+ paused pill) on the
                  left, the primary Run action and the quiet ⚙ Details toggle
                  on the right. Everything else lives in the tray below. */}
              <div className="tomte-hero-top">
                <div className="tomte-hero-identity">
                  <div className="tomte-hero-title-row">
                    <h2 className="tomte-hero-name">{activeTomte.name}</h2>
                    {/* Paused wins over mood: exactly one unambiguous
                        operational badge, never "done" + "paused" side by side. */}
                    {activeTomte.paused ? (
                      <span
                        className="pill pill-muted"
                        data-tomte-status-badge="paused"
                      >
                        paused
                      </span>
                    ) : (
                      <span
                        className="tomte-mood-label"
                        data-mood={activeTomte.mood}
                        data-tomte-status-badge="mood"
                      >
                        {MOOD_LABEL[activeTomte.mood]}
                      </span>
                    )}
                  </div>
                  <div className="tomte-hero-role">{activeTomte.role}</div>
                </div>

                <div className="tomte-hero-actions">
                  <button
                    type="button"
                    className="btn btn-primary"
                    data-tomte-run-now
                    disabled={
                      heroBusy !== null ||
                      activeTomte.paused ||
                      activeTomte.mood === "working"
                    }
                    onClick={() => void handleRunNow()}
                  >
                    {heroBusy === "run" ? "Starting…" : "Run"}
                  </button>
                  {/* Pause/Resume sits directly beside Run in the header so
                      the primary lifecycle controls live together (P2 #16). */}
                  <button
                    type="button"
                    className="btn"
                    data-tomte-pause-toggle
                    disabled={heroBusy !== null}
                    onClick={() => void handlePauseToggle()}
                  >
                    {activeTomte.paused ? "Resume" : "Pause"}
                  </button>
                  <button
                    type="button"
                    className="btn btn-quiet"
                    data-tomte-details-toggle
                    aria-expanded={heroDetailsOpen}
                    onClick={() => setHeroDetailsOpen((v) => !v)}
                  >
                    {heroDetailsOpen ? "Details ▴" : "Details ▾"}
                  </button>
                  <button
                    type="button"
                    className="icon-btn mobile-only"
                    aria-label="open tomte menu"
                    data-tomte-mobile-menu
                    onClick={onOpenMobileRail}
                  >
                    <MenuIcon />
                  </button>
                </div>
              </div>
            </div>
          </section>

          {/* Collapsible Details/Controls tray: the bells and whistles, one
              quiet click away, collapsed by default so the header stays airy.
              All data-tomte-* hooks preserved for E2E. */}
          {heroDetailsOpen && (
            <div className="tomte-details-tray" data-tomte-details-tray>
              <div className="tomte-hero-meta">
                <TomteModelSwitcher
                  name={activeTomte.name}
                  options={heroModelOptions}
                  value={activeTomte.model ?? ""}
                  busy={modelSwitching}
                  defaultLabel={
                    harnessUsesEndpoint(
                      activeTomte.harness || "native",
                      availableHarnesses,
                    )
                      ? "server default"
                      : `${harnessName(activeTomte.harness, availableHarnesses)} default`
                  }
                  onSwitch={(m) => void handleQuickModelSwitch(m)}
                />
                <span className="chip">
                  {autonomyLabel(activeTomte.autonomy_level)}
                </span>
                {activeTomte.loop_preset && (
                  <span className="chip">
                    {loopPresetLabel(activeTomte.loop_preset)}
                  </span>
                )}
                {activeTomte.schedule_summary && (
                  <span className="chip">{activeTomte.schedule_summary}</span>
                )}
                {activeTomte.active_loop && (
                  <span className="pill pill-live">
                    loop {activeTomte.active_loop.preset || activeTomte.active_loop.status}{" "}
                    · {activeTomte.active_loop.iteration}/
                    {activeTomte.active_loop.max_iterations}
                  </span>
                )}
                {(activeTomte.project_ids ?? []).map((pid) => {
                  const proj = projectMap.get(pid);
                  return (
                    <span key={pid} className="tomte-project-pill">
                      {proj ? projectDisplayName(proj) : pid}
                    </span>
                  );
                })}
              </div>

              <div className="tomte-hero-actions tomte-details-actions">
                {/* Voice lives in the Voice ▾ popover (and Soul/Setup tab) —
                    a second picker + audition cluster here duplicated it.
                    Pause/Resume moved to the header beside Run (P2 #16). */}
                <button
                  type="button"
                  className="btn"
                  data-tomte-escalate-open
                  onClick={openEscalateModal}
                >
                  Escalate to Projects →
                </button>

                <button
                  type="button"
                  className="icon-btn"
                  title="Refresh Tomte details"
                  aria-label="Refresh Tomte details"
                  onClick={() => void onRefreshTomte(activeTomte.id)}
                >
                  <RefreshIcon />
                </button>
              </div>
            </div>
          )}

          {/* Sub-Tabs: Talk-first order */}
          <nav
            className="tomte-tabs"
            data-tomte-tabs
            aria-label="Tomte workspace tabs"
          >
            <button
              type="button"
              className={"tomte-tab" + (activeTab === "talk" ? " active" : "")}
              data-tomte-tab="talk"
              aria-selected={activeTab === "talk"}
              onClick={() => selectTab("talk")}
            >
              <span>Talk</span>
            </button>

            <button
              type="button"
              className={"tomte-tab" + (activeTab === "log" ? " active" : "")}
              data-tomte-tab="log"
              aria-selected={activeTab === "log"}
              onClick={() => selectTab("log")}
            >
              <span>Log</span>
            </button>

            <button
              type="button"
              className={"tomte-tab" + (activeTab === "needs" ? " active" : "")}
              data-tomte-tab="needs"
              aria-selected={activeTab === "needs"}
              onClick={() => selectTab("needs")}
            >
              <span>Needs You</span>
              {needsCount > 0 && (
                <span className="tomte-tab-badge">{needsCount}</span>
              )}
            </button>

            {/* Quiet secondary tabs: Playbooks and Soul & Setup sit at the far
                right of the strip — still 1 click away, data hooks intact. */}
            <span className="tomte-tabs-spacer" aria-hidden="true" />
            <button
              type="button"
              className={
                "tomte-tab tomte-tab-quiet" +
                (activeTab === "skills" ? " active" : "")
              }
              data-tomte-tab="skills"
              aria-selected={activeTab === "skills"}
              onClick={() => selectTab("skills")}
            >
              <span>Playbooks</span>
            </button>

            <button
              type="button"
              className={
                "tomte-tab tomte-tab-quiet" +
                (activeTab === "soul" ? " active" : "")
              }
              data-tomte-tab="soul"
              aria-selected={activeTab === "soul"}
              onClick={() => selectTab("soul")}
            >
              <span>Soul &amp; Schedule</span>
            </button>
          </nav>

          {/* Tab 1: Talk (default) */}
          {activeTab === "talk" && (
            <div className="tomte-tab-panel" data-tomte-panel="talk">
              {needsCount > 0 && (
                <button
                  type="button"
                  data-tomte-needs-banner
                  className="tomte-needs-banner"
                  onClick={() => selectTab("needs")}
                >
                  <span>{needsBannerLabel}</span>
                </button>
              )}

              <div className="tomte-talk">
                <div
                  className="tomte-talk-scroll"
                  ref={talkScrollRef}
                  onScroll={handleTalkScroll}
                >
                  {talkOnly.length === 0 && !showTalkLiveBlock ? (
                    <div className="tomte-empty-panel">
                      Direct chat with {activeTomte.name}. Scheduled patrols
                      stay in Autonomous Log.
                    </div>
                  ) : (
                    <>
                      {renderTranscript(talkOnly)}

                      {showTalkLiveBlock && (
                        <TomteTalkStream
                          liveKey={talkThreadId ?? activeTomte.id}
                          transcript={talkLive.transcript}
                          working={talkWorking}
                          held={talkLive.held}
                          name={activeTomte.name}
                          startedAt={talkLive.session?.started_at}
                        />
                      )}
                    </>
                  )}

                  {talkWorking && !activeTurnIsOperator && (
                    <button
                      type="button"
                      className="tomte-round-chip"
                      data-tomte-round-chip
                      onClick={() => selectTab("log")}
                    >
                      Round in progress → Autonomous Log
                    </button>
                  )}
                </div>

                {(pendingHeld.length > 0 ||
                  pendingQuestions.length > 0 ||
                  pendingSecrets.length > 0) && (
                  <div
                    className="tomte-talk-approvals"
                    data-tomte-talk-approvals
                    aria-label="Pending approvals for this Tomte"
                  >
                    <div className="tomte-talk-approvals-head">
                      <span>
                        Needs your approval (
                        {pendingHeld.length +
                          pendingQuestions.length +
                          pendingSecrets.length}
                        )
                      </span>
                      <button
                        type="button"
                        className="tomte-talk-approvals-open"
                        onClick={() => selectTab("needs")}
                      >
                        Open full tab
                      </button>
                    </div>
                    <div className="tomte-talk-approvals-list">
                      {renderNeedsItems()}
                    </div>
                  </div>
                )}

                <ComposerShell
                  formClassName="tomte-talk-composer"
                  formProps={{
                    onSubmit: (ev) => void submitTalk(ev),
                  }}
                  textarea={
                    <textarea
                      ref={talkInputRef}
                      className="input tomte-talk-input"
                      data-tomte-talk-input
                      rows={2}
                      value={talkDraft}
                      disabled={!activeTomte.thread_id || sendingTalk}
                      aria-label={`Message ${activeTomte.name} (${talkSendHint})`}
                      placeholder={
                        activeTomte.thread_id
                          ? `Message ${activeTomte.name}…`
                          : "Thread initializes on first run…"
                      }
                      onChange={(ev) => updateTalkDraft(ev.target.value)}
                      onKeyDown={handleTalkKeyDown}
                    />
                  }
                  voice={inspectorVoiceControls}
                  hint={talkSendHint}
                  actions={
                    <>
                      {talkWorking && activeTomte.thread_id && (
                        <button
                          type="button"
                          className="btn btn-stop"
                          data-tomte-talk-stop
                          disabled={stoppingTalk}
                          onClick={() => void handleStopTalk()}
                          title="Stop running turn"
                        >
                          <StopIcon />
                          <span>{stoppingTalk ? "Stopping…" : "Stop"}</span>
                        </button>
                      )}
                      <button
                        type="submit"
                        className="btn btn-primary"
                        data-tomte-talk-send
                        disabled={
                          !activeTomte.thread_id ||
                          sendingTalk ||
                          talkDraft.trim() === ""
                        }
                        // No onClick on purpose: the form's onSubmit (formProps
                        // above) is the one and only send trigger, so
                        // Enter-to-send and the button can never double-fire.
                        // While a turn runs the primary action queues
                        // (Composer.tsx parity); steering needs Alt/Ctrl/Cmd+Enter.
                      >
                        <ArrowUpIcon />
                        <span>
                          {sendingTalk
                            ? "Sending…"
                            : talkWorking
                              ? "Queue"
                              : "Send"}
                        </span>
                      </button>
                    </>
                  }
                />
              </div>
            </div>
          )}

          {/* Tab 2: Autonomous Log */}
          {activeTab === "log" && (
            <TomteLogTab
              showLiveBlock={showLogLiveBlock}
              liveBlock={
                <TomteTalkStream
                  liveKey={`log:${talkThreadId ?? activeTomte.id}`}
                  transcript={talkLive.transcript}
                  working={talkWorking}
                  held={talkLive.held}
                  name={activeTomte.name}
                  startedAt={talkLive.session?.started_at}
                />
              }
              detailLoading={detailLoading}
              hasDetail={activeDetail !== null}
              journalEntries={autonomousJournalEntries}
              logMsgs={logMsgs}
              logMsgsByTurn={logMsgsByTurn}
              toolsByTurn={talkToolsByTurn}
              renderTranscript={renderTranscript}
              runDisabled={heroBusy !== null || activeTomte.paused}
              onRunNow={() => void handleRunNow()}
            />
          )}

          {/* Tab 3: Needs You */}
          {activeTab === "needs" && (
            <div className="tomte-tab-panel" data-tomte-panel="needs">
              {detailLoading && !activeDetail ? (
                <div className="tomte-empty-panel">Loading pending items…</div>
              ) : pendingHeld.length === 0 &&
                pendingQuestions.length === 0 &&
                pendingSecrets.length === 0 ? (
                <div className="tomte-empty-panel">Nothing waiting on you</div>
              ) : (
                <div className="tomte-needs-list">{renderNeedsItems()}</div>
              )}
            </div>
          )}

          {/* Tab 4: Skills */}
          {activeTab === "skills" && activeTomte && (
            <div className="tomte-tab-panel" data-tomte-panel="skills">
              <TomteSkillsPanel
                activeTomte={{ id: activeTomte.id, name: activeTomte.name }}
                allTomtes={tomtes.map((t) => ({ id: t.id, name: t.name }))}
              />
            </div>
          )}

          {/* Tab 5: Soul & Schedule */}
          {activeTab === "soul" && (
            <TomteSoulTab
              liveProjects={liveProjects}
              availableHarnesses={availableHarnesses}
              liveEndpoints={liveEndpoints}
              defaultModel={defaultModel}
              editModelOptions={editModelOptions}
              voiceOptions={sortedVoiceOptions}
              name={eName}
              role={eRole}
              soul={eSoul}
              projectIds={eProjectIds}
              harness={eHarness}
              endpointId={eEndpointId}
              model={eModel}
              harnessUsesEndpoint={harnessUsesEndpoint(eHarness, availableHarnesses)}
              autonomy={eAutonomy}
              loopPreset={eLoopPreset}
              voice={eVoice}
              schedKind={eSchedKind}
              intervalMins={eIntervalMins}
              timesOfDay={eTimesOfDay}
              weekdays={eWeekdays}
              onChangeName={(v) => {
                setEName(v);
                setSavedFlash(false);
              }}
              onChangeRole={(v) => {
                setERole(v);
                setSavedFlash(false);
              }}
              onChangeSoul={(v) => {
                setESoul(v);
                setSavedFlash(false);
              }}
              onChangeProjectIds={(v) => {
                setEProjectIds(v);
              }}
              onChangeHarness={(v) => {
                setEHarness(v);
                // A model chosen for another harness never transfers; the
                // server drops it on a harness switch too.
                if (v !== eHarness) setEModel("");
                if (!harnessUsesEndpoint(v, availableHarnesses)) setEEndpointId("");
                setSavedFlash(false);
              }}
              onChangeEndpointId={(v) => {
                setEEndpointId(v);
                setSavedFlash(false);
              }}
              onChangeModel={(v) => {
                setEModel(v);
                setSavedFlash(false);
              }}
              onChangeAutonomy={(v) => {
                setEAutonomy(v);
                setSavedFlash(false);
              }}
              onChangeLoopPreset={(v) => {
                setELoopPreset(v);
                setSavedFlash(false);
              }}
              onChangeVoice={(v) => {
                setEVoice(v);
                setSavedFlash(false);
              }}
              onSchedKindChange={(kind) => {
                setESchedKind(kind);
                setESchedTouched(true);
                setSavedFlash(false);
              }}
              onIntervalMinsChange={(mins) => {
                setEIntervalMins(mins);
                setESchedTouched(true);
                setSavedFlash(false);
              }}
              onTimesOfDayChange={(times) => {
                setETimesOfDay(times);
                setESchedTouched(true);
                setSavedFlash(false);
              }}
              onWeekdaysChange={(days) => {
                setEWeekdays(days);
                setESchedTouched(true);
                setSavedFlash(false);
              }}
              savingSoul={savingSoul}
              savedFlash={savedFlash}
              deleteArmed={deleteArmed}
              deleting={deleting}
              onArmDelete={() => setDeleteArmed(true)}
              onDisarmDelete={() => setDeleteArmed(false)}
              onDelete={() => void handleDelete()}
              onSave={(ev) => void handleSaveSoul(ev)}
            />
          )}
        </div>

        {/* Escalate to Projects modal */}
        {escalateOpen && (
          <div
            className="dialog-backdrop"
            data-tomte-escalate-modal
            onClick={() => {
              if (!escalating) setEscalateOpen(false);
            }}
          >
            <div
              className="dialog"
              role="dialog"
              aria-modal="true"
              aria-labelledby="tomte-escalate-title"
              onClick={(ev) => ev.stopPropagation()}
            >
              <form
                className="form dialog-form"
                onSubmit={(ev) => void handleEscalateSubmit(ev)}
              >
                <div id="tomte-escalate-title" className="dialog-title">
                  Escalate {activeTomte.name} to Projects
                </div>
                <div className="meta">
                  Creates an engineering thread in the chosen project carrying
                  this tomte&apos;s findings and context.
                </div>

                {liveProjects.length === 0 && projects.length === 0 ? (
                  <div className="banner" role="status">
                    <span className="banner-text">
                      No projects available. Add a project in Projects mode first.
                    </span>
                  </div>
                ) : (
                  <div className="field">
                    <label className="label" htmlFor="tomte-escalate-project">
                      Target Project
                    </label>
                    <select
                      id="tomte-escalate-project"
                      className="input"
                      value={escProjectId}
                      onChange={(ev) => setEscProjectId(ev.target.value)}
                      required
                    >
                      {(liveProjects.length > 0 ? liveProjects : projects).map(
                        (p) => (
                          <option key={p.id} value={p.id}>
                            {projectDisplayName(p)}
                          </option>
                        ),
                      )}
                    </select>
                  </div>
                )}

                <div className="field">
                  <label className="label" htmlFor="tomte-escalate-thread-title">
                    Title (optional)
                  </label>
                  <input
                    id="tomte-escalate-thread-title"
                    type="text"
                    className="input"
                    value={escTitle}
                    onChange={(ev) => setEscTitle(ev.target.value)}
                    placeholder={`e.g. Follow up on ${activeTomte.name}'s findings`}
                  />
                </div>

                <div className="field">
                  <label className="label" htmlFor="tomte-escalate-note">
                    Operator Note (optional)
                  </label>
                  <textarea
                    id="tomte-escalate-note"
                    className="input"
                    rows={3}
                    value={escNote}
                    onChange={(ev) => setEscNote(ev.target.value)}
                    placeholder="Context or focus for the engineering thread…"
                  />
                </div>

                <div className="btn-row">
                  <button
                    type="button"
                    className="btn-ghost"
                    disabled={escalating}
                    onClick={() => setEscalateOpen(false)}
                  >
                    Cancel
                  </button>
                  <button
                    type="submit"
                    className="btn btn-primary"
                    disabled={escalating || !escProjectId}
                  >
                    {escalating ? "Escalating…" : "Escalate to Projects →"}
                  </button>
                </div>
              </form>
            </div>
          </div>
        )}
    </div>
  );

  return renderTomteInspector();
}

