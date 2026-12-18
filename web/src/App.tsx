import {
  lazy,
  memo,
  Suspense,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type FormEvent,
} from "react";
import {
  api,
  apiUpdates,
  ApiError,
  isAbortError,
  type DecisionRecord,
  type HarnessInfo,
  type InferenceEndpoint,
  type CreateThreadTaskRequest,
  type PackLoopPresetRef,
  type PackSkillRef,
  type PackSquadRoleRef,
  type MessageAttachment,
  type MessagesResponse,
  type MessageView,
  type Project,
  type SessionSurface,
  type SetupStatus,
  type ChildTask,
  type ScheduledTask,
  type SecretRequest,
  type Thread,
  type ThreadPullRequest,
  type ThreadPullsResponse,
  type ThreadSendRecord,
  type TrustLease,
  type PreviewStatusResponse,
  type QueuedMessage,
  type TurnView,
  type UserQuestion,
  type VisualArtifact,
  type WorkspaceStrategy,
} from "./api";
import { ErrorBoundary } from "./ErrorBoundary";
import { SignInView } from "./components/SignInView";
import { AntigravityQuota } from "./AntigravityQuota";
import type { AutotilePaneData } from "./AutotileGrid";
import {
  addTile,
  AUTOTILE_DRAG_MIME,
  computeGridLayout,
  enterTiledWithPair,
  exitTiledMode,
  focusTile,
  loadAutotileState,
  MAX_AUTOTILE_PANES,
  pickAutoFocusTarget,
  pruneMissingTiles,
  removeTile,
  saveAutotileState,
  setAutoFocus,
  toggleZoomTile,
  type AutotileSignal,
  type AutotileState,
} from "./autotileState";
import {
  clampWorktreeDrawerWidth,
  DEFAULT_WORKTREE_DRAWER_WIDTH,
  INITIAL_DRAWER_EXPAND_STATE,
  loadWorktreeDrawerWidth,
  acceptPanelWorktreeHead,
  reconcileWorktreeHead,
  saveWorktreeDrawerWidth,
  toggleManualDrawerExpand,
  transitionDrawerForViewMode,
  workspaceOwnershipInfo,
  type DiffNavigationRequest,
  type DrawerExpandState,
  type TaggedWorktreeHead,
} from "./gitPanelShared";
import { HeldCardView } from "./HeldCards";
import { TrustLeasePill } from "./TrustLeasePill";
import {
  beginLeaseFetch,
  bumpLeaseSeq,
  nextLeaseExpiryDelayMs,
  pruneExpiredLeases,
  pruneExpiredLeasesMap,
  shouldApplyLeaseFetch,
  shouldRefreshLeasesOnFrame,
} from "./trustLeaseState";
import {
  canDismissRailDialog,
  formatSessionModeSummary,
  pickDefaultHarness,
  projectDisplayName,
  resolveRefreshedSelection,
  runAddProjectFlow,
  harnessName,
  threadDisplayTitle,
} from "./appShared";
import { Composer, useComposerInsertQueue } from "./Composer";
import {
  ArchiveIcon,
  EllipsisIcon,
  FolderPlusIcon,
  GearIcon,
  RestoreIcon,
} from "./appIcons";
import {
  AppTopBar,
  MobileBottomTabs,
  useIsPhone,
} from "./AppTopBar";
import { relativeAge } from "./heldShared";
import {
  loadRailDock,
  loadRightRailOpen,
  RAIL_DOCK_KEY,
  saveRightRailOpen,
  shouldHandleDrawerHotkey,
  type RailDock,
} from "./liveState";
import {
  loadLastProjectId,
  loadLastThreadId,
  loadLastTomteId,
  reconcileSelectedTomte,
  restoreProjectThread,
  saveLastProjectId,
  saveLastThreadId,
  saveLastTomteId,
} from "./focusState";
import {
  isOlderSessionFrame,
  liveStore,
  useAllLiveStatus,
  type ThreadLiveStatus,
} from "./liveStore";
import { dispatchPaletteAction } from "./toolPairing";
import {
  FirstRunModelNudge,
  ProjectsEmptyLanding,
  needsHarnessesForProjectsLanding,
} from "./components/FirstRunModelNudge";
import { TurnBlock, VisualArtifactList } from "./TranscriptTurn";
import { LiveTranscript } from "./LiveTranscript";
import {
  ChildTasksBar,
  QuestionCard,
  SecretRequestCard,
  ThreadCompanionsBar,
  ThreadPullsBar,
  ThreadSendsBar,
} from "./OperatorPanels";
import {
  ThreadLoopsBar,
  type ThreadLoopSummary,
} from "./LoopsAutomationsPanel";

const SettingsView = lazy(() => import("./SettingsView"));
const FirstRunWizard = lazy(() =>
  import("./components/FirstRunWizard").then((m) => ({
    default: m.FirstRunWizard,
  })),
);
const RightRailDrawer = lazy(() =>
  import("./RightRailDrawer").then((m) => ({
    default: m.RightRailDrawer,
  })),
);
const AutotileGrid = lazy(() =>
  import("./AutotileGrid").then((m) => ({
    default: m.AutotileGrid,
  })),
);
const GitPanel = lazy(() =>
  import("./GitPanel").then((m) => ({ default: m.GitPanel })),
);
const PreviewPanel = lazy(() =>
  import("./PreviewPanel").then((m) => ({ default: m.PreviewPanel })),
);
const ProjectSettingsModal = lazy(() =>
  import("./ProjectSettingsModal").then((m) => ({
    default: m.ProjectSettingsModal,
  })),
);
const NewProjectForm = lazy(() =>
  import("./NewForms").then((m) => ({ default: m.NewProjectForm })),
);
const NewThreadForm = lazy(() =>
  import("./NewForms").then((m) => ({ default: m.NewThreadForm })),
);
const SchedulesPanel = lazy(() => import("./SchedulesPanel"));
const ThreadPalette = lazy(() => import("./ThreadPalette"));

const EMPTY_LOOP_SUMMARY: ThreadLoopSummary = {
  active: false,
  activeStatus: null,
  activeIteration: 0,
  activeMaxIterations: 0,
  total: 0,
};
import { writeClipboard } from "./clipboard";
import { artifactHtmlCache, surfaceCache } from "./threadCache";
import { effectiveTheme, saveTheme } from "./theme";
import { clearDraft, loadDraft } from "./draftStorage";
import {
  snapshotSteerCheckpoint,
  type SteerCheckpoint,
} from "./composerUx";
import {
  armOrExecute,
  disarmPrAction,
  IDLE_PR_ACTION_STATE,
  prActionPath,
  settlePrAction,
  type PrActionKind,
  type PrActionUiState,
} from "./prActions";
import { Tomte } from "./TomteAvatar";
import { buildTomteTilePreview } from "./tomteTalkFilter";
import {
  isSessionWorking,
  isThreadLive,
  isThreadWorking,
  workingSession,
} from "./threadState";
import {
  buildProjectSidebarTree,
  isActiveSubagentStatus,
  isSubagentThread,
  loadDismissedFailedSubagents,
  saveDismissedFailedSubagents,
  type SidebarTreeNode,
  type SubagentRuntimeSignals,
  type SubagentStatus,
} from "./subagentTree";
import type { SettingsTabId } from "./SettingsStudio";
import {
  buildTomteThreadIds,
  collectNonTomteScheduledTasks,
  collectScheduledThreads,
  isGroupCollapsed,
  isTomteSubagent,
  loadGroupCollapsed,
  saveGroupCollapsed,
  scheduledTaskSummary,
  sortScheduledThreadsNewestFirst,
  type SidebarGroupId,
} from "./sidebarGroups";
import {
  ArrowDownIcon,
  BranchIcon,
  ChevronIcon,
  CloseIcon,
  FolderIcon,
  MenuIcon,
  PlusIcon,
  SearchIcon,
  TrashIcon,
} from "./ui";
import {
  computeActiveThreadStreamIds,
  isAlreadyTerminalStopError,
  openThreadEvents,
  shouldPollTomtes,
  type PayloadHeldStep,
  type PayloadSessionStopped,
  type PayloadSnapshot,
  type ThreadStream,
  type WsEnvelope,
} from "./events";
import "./styles.css";
import {
  buildModeHash,
  isTomteMutatingTool,
  loadSavedMode,
  modeForAltKey,
  parseModeHash,
  saveMode,
  type WorkbenchMode,
} from "./modes";
import {
  modesApi,
  type ChatThread,
  type CreateChatRequest,
  type TomteDetailResponse,
  type TomteRecord,
} from "./modesApi";
import { normalizeLaneKey } from "./laneCapacityState";
import type { LaneOccupant } from "./laneCapacityApi";
import {
  AutoSpeakTracker,
  VoicePlaybackController,
  loadAutoSpeakPreference,
  loadPreferredVoice,
  loadVoiceSummarizePref,
  saveAutoSpeakPreference,
  savePreferredVoice,
  saveVoiceSummarizePref,
} from "./voiceClient";
import { fetchVoices, type VoiceOption } from "./voiceApi";
import { VoiceProvider } from "./VoiceContext";
import {
  MAX_TOMTE_STAGE,
  addTomteToStage,
  enterTomteStageWithPair,
  focusStageTomte,
  isTomteDragEvent,
  loadTomteStageState,
  pruneMissingTomtes,
  removeTomteFromStage,
  TOMTE_DRAG_MIME,
  reorderStageTomtes,
  saveTomteStageState,
  setStageAutoFocus,
  toggleZoomStageTomte,
  type TomteStageState,
} from "./tomteStageState";
const ChatSidebar = lazy(() =>
  import("./ChatWorkspace").then((m) => ({ default: m.ChatSidebar })),
);
const ChatWorkspace = lazy(() =>
  import("./ChatWorkspace").then((m) => ({ default: m.ChatWorkspace })),
);
const DesignSidebar = lazy(() =>
  import("./DesignStudio").then((m) => ({ default: m.DesignSidebar })),
);
const DesignStudio = lazy(() =>
  import("./DesignStudio").then((m) => ({ default: m.DesignStudio })),
);
const TomteSidebar = lazy(() =>
  import("./TomteWorkspace").then((m) => ({ default: m.TomteSidebar })),
);
const TomteWorkspace = lazy(() =>
  import("./TomteWorkspace").then((m) => ({ default: m.TomteWorkspace })),
);

// Task 2.5: the streaming view runs off the per-thread WS stream (one socket
// per thread shown, contract: rail + view share the stream, no polling).
// The rail's live dot and held stripe are driven by the same state.

// A lane is one model name on one connected endpoint. LiteLLM publishes
// its roles (worker, medium, fast, …) as /v1/models ids; the option value
// carries the endpoint id so choosing a lane sets both selectors at once.
const EMPTY_PROJECTS: Project[] = [];
const EMPTY_THREADS: Thread[] = [];
const EMPTY_ARTIFACTS: VisualArtifact[] = [];
const EMPTY_MESSAGES: MessageView[] = [];

// localStorage key for the Projects & Chat TTS voice preference.
const CHAT_VOICE_KEY = "wb.voice.chatVoice";
const EMPTY_HARNESSES: HarnessInfo[] = [];
const EMPTY_ENDPOINTS: InferenceEndpoint[] = [];
const EMPTY_PACK_SKILLS: PackSkillRef[] = [];
const EMPTY_PACK_LOOP_PRESETS: PackLoopPresetRef[] = [];
const EMPTY_PACK_SQUAD_ROLES: PackSquadRoleRef[] = [];
const EMPTY_PULLS: ThreadPullRequest[] = [];
const EMPTY_STEER_CHECKPOINTS: SteerCheckpoint[] = [];
const EMPTY_STEER_LINES: string[] = [];
const EMPTY_SECRETS: SecretRequest[] = [];
const EMPTY_QUESTIONS: UserQuestion[] = [];
const EMPTY_SENDS: ThreadSendRecord[] = [];
const EMPTY_SCHEDULES: ScheduledTask[] = [];
const EMPTY_QUEUED: QueuedMessage[] = [];
const EMPTY_CHILD_TASKS: ChildTask[] = [];
const EMPTY_DECISIONS: DecisionRecord[] = [];
const EMPTY_LEASES: TrustLease[] = [];
const MAX_CACHED_MSGS_THREADS = 25;
let optimisticSeq = 0;

function setCappedMsgs(
  prev: Record<string, MessagesResponse | null>,
  tid: string,
  value: MessagesResponse | null,
  pinnedTid?: string | null,
): Record<string, MessagesResponse | null> {
  const next: Record<string, MessagesResponse | null> = {};
  for (const [k, v] of Object.entries(prev)) {
    if (k !== tid) next[k] = v;
  }
  next[tid] = value;
  const keys = Object.keys(next);
  let idx = 0;
  while (
    Object.keys(next).length > MAX_CACHED_MSGS_THREADS &&
    idx < keys.length
  ) {
    const candidate = keys[idx++];
    if (candidate !== tid && candidate !== pinnedTid) {
      delete next[candidate];
    }
  }
  return next;
}

// The rail's dock (Task 9.6): the operator's choice, persisted in
// localStorage (client chrome, not a server contract). Right is the default;
// the activity sidebar docks opposite (right rail → activity left). The
// key/docks/loader live in liveState.ts (pure-Node testable).

// The shortcut modifier as the platform names it.
const MOD_KEY =
  typeof navigator !== "undefined" && /Mac|iPhone|iPad/.test(navigator.platform)
    ? "⌘"
    : "Ctrl+";

// The held queue is REST-sourced (the frames carry no args; the record is
// the content). These frame kinds move the queue, so a frame of any of them
// re-fetches the thread's /held and reconciles the cards + the rail pill.
// tool_end is a trigger because the server fills the decision record's
// outcome before emitting the frame — the card's evidence lands with the
// tool line.
const HELD_TRIGGERS = new Set([
  "held_step",
  "held_resolved",
  "policy_denied",
  "tool_end",
  "snapshot",
  "session_started",
  "done",
  "session_stopped",
]);

function CopyMenu() {
  const [menu, setMenu] = useState<{
    x: number;
    y: number;
    field: boolean;
    text: string;
  } | null>(null);
  const fieldRef = useRef<HTMLInputElement | HTMLTextAreaElement | null>(null);

  useEffect(() => {
    const onMenu = (ev: MouseEvent): void => {
      // Wave 3.7 QA (Track Q3 fix 5): text fields keep the NATIVE
      // contextmenu so the browser/WebView spellcheck suggestions work —
      // the custom copy menu previously preventDefault()'d every right-click
      // on every textarea and replaced the spellcheck menu.
      const field = textField(ev.target);
      const selected = window.getSelection()?.toString() ?? "";
      if (field !== null) return; // native contextmenu (spellcheck) stays
      if (selected === "") return;
      ev.preventDefault();
      fieldRef.current = null;
      setMenu({
        x: ev.clientX,
        y: ev.clientY,
        field: false,
        text: selected,
      });
    };
    const close = (): void => setMenu(null);
    const onKey = (ev: KeyboardEvent): void => {
      if (ev.key === "Escape") close();
    };
    document.addEventListener("contextmenu", onMenu);
    document.addEventListener("mousedown", close);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("contextmenu", onMenu);
      document.removeEventListener("mousedown", close);
      document.removeEventListener("keydown", onKey);
    };
  }, []);

  if (menu === null) return null;
  const left = Math.max(8, Math.min(menu.x, window.innerWidth - 168));
  const top = Math.max(
    8,
    Math.min(menu.y, window.innerHeight - (menu.field ? 168 : 48)),
  );
  const copy = (): void => {
    void writeClipboard(menu.text);
    setMenu(null);
  };
  const cut = (): void => {
    const el = fieldRef.current;
    if (el === null) return;
    const start = el.selectionStart ?? 0;
    const end = el.selectionEnd ?? 0;
    void writeClipboard(el.value.slice(start, end));
    writeField(el, el.value.slice(0, start) + el.value.slice(end), start);
    setMenu(null);
  };
  const paste = (): void => {
    const el = fieldRef.current;
    if (el === null) return;
    void navigator.clipboard
      .readText()
      .then((clip) => {
        const start = el.selectionStart ?? el.value.length;
        const end = el.selectionEnd ?? start;
        writeField(
          el,
          el.value.slice(0, start) + clip + el.value.slice(end),
          start + clip.length,
        );
      })
      .catch(() => {
        // Keyboard paste still works when the page cannot read the clipboard.
      })
      .finally(() => setMenu(null));
  };
  const selectAll = (): void => {
    const el = fieldRef.current;
    if (el === null) return;
    el.focus();
    el.setSelectionRange(0, el.value.length);
    setMenu(null);
  };
  return (
    <div
      className="ctx-menu"
      data-context-menu
      style={{ left, top }}
      onMouseDown={(ev) => {
        ev.preventDefault();
        ev.stopPropagation();
      }}
    >
      {menu.field && (
        <button type="button" data-context-cut onClick={cut}>
          Cut
        </button>
      )}
      <button type="button" data-context-copy onClick={copy}>
        Copy
      </button>
      {menu.field && (
        <button type="button" data-context-paste onClick={paste}>
          Paste
        </button>
      )}
      {menu.field && (
        <button type="button" data-context-select-all onClick={selectAll}>
          Select all
        </button>
      )}
    </div>
  );
}

function textField(
  target: EventTarget | null,
): HTMLInputElement | HTMLTextAreaElement | null {
  if (target instanceof HTMLTextAreaElement) return target;
  if (target instanceof HTMLInputElement) {
    const skip = [
      "checkbox",
      "radio",
      "file",
      "button",
      "submit",
      "reset",
      "range",
      "color",
    ];
    if (!skip.includes(target.type)) return target;
  }
  return null;
}

function writeField(
  el: HTMLInputElement | HTMLTextAreaElement,
  value: string,
  caret: number,
): void {
  const proto =
    el instanceof HTMLTextAreaElement
      ? HTMLTextAreaElement.prototype
      : HTMLInputElement.prototype;
  Object.getOwnPropertyDescriptor(proto, "value")?.set?.call(el, value);
  el.dispatchEvent(new Event("input", { bubbles: true }));
  el.setSelectionRange(caret, caret);
}

// ---------------------------------------------------------------------------
// Multi-Stream Autotile Cockpit (Wave 2 integration). Pure helpers live here
// (exported for vitest — App.tsx is pure-Node importable: no side effects at
// module scope); the state engine itself lives in autotileState.ts.
// ---------------------------------------------------------------------------

/** Does a drag event carry the sidebar's thread payload (not a file drop)? */
export function isThreadDragEvent(
  types: ReadonlyArray<string> | { includes: (mime: string) => boolean },
): boolean {
  if (Array.isArray(types)) return types.includes(AUTOTILE_DRAG_MIME);
  return types.includes(AUTOTILE_DRAG_MIME);
}

/** The dropped thread id from a thread drag, or null for file drops. */
export function readThreadDragId(
  getData: (mime: string) => string,
  fallbackId?: string | null,
): string | null {
  let primary = "";
  try {
    primary = getData(AUTOTILE_DRAG_MIME);
  } catch {
    primary = "";
  }
  if (primary.trim() !== "") return primary.trim();
  // Legacy fallback (the same payload rides under text/plain).
  let legacy = "";
  try {
    legacy = getData("text/plain");
  } catch {
    legacy = "";
  }
  if (legacy.trim() !== "") return legacy.trim();
  const fb = typeof fallbackId === "string" ? fallbackId.trim() : "";
  return fb !== "" ? fb : null;
}

/** Monotonic per-thread sequence pair for the auto-focus picker. */
export interface AutotileSeqs {
  alertSeq: number;
  finishedSeq: number;
}

/** One per-thread signal record for pickAutoFocusTarget. */
export interface ThreadAutotileSignals {
  hasAlert: boolean;
  alertSeq: number;
  finishedSeq: number;
}

/**
 * Merge the live store's per-thread state into one AutotileSignal per tiled
 * thread: an alert is a pending held decision, question, or secret; a
 * finished turn bumps finishedSeq (only on the running → idle transition,
 * which the caller detects via the previous session presence).
 */
export function buildAutotileSignals(
  tileIds: ReadonlyArray<string>,
  records: Readonly<Record<string, ThreadAutotileSignals>>,
): AutotileSignal[] {
  const out: AutotileSignal[] = [];
  for (const tid of tileIds) {
    const rec = records[tid];
    out.push({
      threadId: tid,
      hasAlert: rec?.hasAlert ?? false,
      alertSeq: rec?.alertSeq ?? 0,
      finishedSeq: rec?.finishedSeq ?? 0,
    });
  }
  return out;
}

/**
 * Decide whether auto-focus may steal the focused pane. The operator is
 * "typing" when the focused tile's composer holds a non-empty draft that was
 * touched recently (within TYPING_FRESH_MS); a non-empty draft alone also
 * suppresses, so focus never yanks input mid-thought.
 */
export function autoFocusSuppressed(
  focusedId: string | null,
  now: number,
  lastTypedAtByThread: Readonly<Record<string, number>>,
  typingFreshMs: number,
): boolean {
  if (focusedId === null) return false;
  const draft = loadDraft(`project:${focusedId}`);
  if (draft.trim().length > 0) return true;
  const lastTyped = lastTypedAtByThread[focusedId] ?? 0;
  return now - lastTyped < typingFreshMs;
}

/** The recent-typing window for auto-focus (ms). */
export const AUTOTILE_TYPING_FRESH_MS = 4000;

/**
 * Record one tiled thread's live snapshot into the edge tracker. Both edges
 * are evaluated INDEPENDENTLY: a turn that finishes straight into a failed
 * session or a pending held record records BOTH the running→idle finish and
 * the false→true alert rise, instead of one `else if` swallowing the other.
 * An unseen thread only establishes its baseline (first paint is not an edge).
 */
export function recordTileEdges(
  prev: Readonly<Record<string, { hasAlert: boolean; running: boolean }>>,
  tid: string,
  cur: { hasAlert: boolean; running: boolean },
  nextSeq: number,
  rec: ThreadAutotileSignals | undefined,
): {
  prevEntry: { hasAlert: boolean; running: boolean };
  recOut: ThreadAutotileSignals;
} {
  const out: ThreadAutotileSignals = {
    hasAlert: cur.hasAlert,
    alertSeq: rec?.alertSeq ?? 0,
    finishedSeq: rec?.finishedSeq ?? 0,
  };
  const prevEntry = prev[tid];
  if (prevEntry === undefined) {
    return { prevEntry: cur, recOut: out };
  }
  if (prevEntry.running && !cur.running) {
    out.finishedSeq = Math.max(out.finishedSeq, nextSeq);
  }
  if (cur.hasAlert && !prevEntry.hasAlert) {
    out.alertSeq = Math.max(out.alertSeq, nextSeq);
  }
  return { prevEntry: cur, recOut: out };
}

/**
 * Picks two distinct eligible project threads to enter Autotile multi-pane
 * mode from the persistent header/rail launcher:
 * - Prefers the currently selected thread as slot #1 when eligible;
 * - Prefers another eligible thread from the same project as slot #2, falling
 *   back to the next eligible thread across live projects.
 */
export function selectAutotileLaunchPair(
  eligibleThreads: readonly Thread[],
  selectedThreadId: string | null,
  selectedProjectId?: string | null,
): [string, string] | null {
  if (eligibleThreads.length < 2) return null;
  const selected =
    selectedThreadId !== null
      ? eligibleThreads.find((t) => t.id === selectedThreadId) ?? null
      : null;
  const first =
    selected ??
    (selectedProjectId
      ? eligibleThreads.find((t) => t.project_id === selectedProjectId)
      : undefined) ??
    eligibleThreads[0]!;
  const second =
    eligibleThreads.find(
      (t) => t.id !== first.id && t.project_id === first.project_id,
    ) ?? eligibleThreads.find((t) => t.id !== first.id);
  if (!second) return null;
  return [first.id, second.id];
}

function AutotileGridIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <rect
        x="2"
        y="2"
        width="5"
        height="5"
        rx="1.1"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.4"
      />
      <rect
        x="9"
        y="2"
        width="5"
        height="5"
        rx="1.1"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.4"
      />
      <rect
        x="2"
        y="9"
        width="5"
        height="5"
        rx="1.1"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.4"
      />
      <rect
        x="9"
        y="9"
        width="5"
        height="5"
        rx="1.1"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.4"
      />
    </svg>
  );
}

export const PINNED_PROJECTS_KEY = "wb.pinnedProjects";
// Re-exported from sidebarGroups (single source of truth) for existing importers.
export { ALL_PROJECTS_COLLAPSED_KEY } from "./sidebarGroups";
import { ALL_PROJECTS_COLLAPSED_KEY } from "./sidebarGroups";
export const ACTIVE_PROJECT_WINDOW_MS = 24 * 60 * 60 * 1000;

export function loadAllProjectsCollapsed(
  storage?: {
    getItem(key: string): string | null;
  } | null,
): boolean {
  if (!storage) return false;
  try {
    return storage.getItem(ALL_PROJECTS_COLLAPSED_KEY) === "true";
  } catch {
    return false;
  }
}

export function saveAllProjectsCollapsed(
  storage: { setItem(key: string, value: string): void } | null | undefined,
  collapsed: boolean,
): void {
  if (!storage) return;
  try {
    storage.setItem(ALL_PROJECTS_COLLAPSED_KEY, collapsed ? "true" : "false");
  } catch {
    // Restricted storage: collapse state stays session-only.
  }
}

/** Kept for backward compatibility: every sidebar group auto-expands while a
 * filter is active (same rule, now shared via sidebarGroups.isGroupCollapsed). */
export function isAllProjectsGroupCollapsed(
  collapsedPref: boolean,
  filterText: string,
): boolean {
  return isGroupCollapsed(collapsedPref, filterText);
}

export function loadPinnedProjects(
  storage?: {
    getItem(key: string): string | null;
  } | null,
): Set<string> {
  if (!storage) return new Set();
  try {
    const raw = storage.getItem(PINNED_PROJECTS_KEY);
    if (!raw) return new Set();
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return new Set();
    return new Set(
      parsed.filter((v): v is string => typeof v === "string" && v !== ""),
    );
  } catch {
    return new Set();
  }
}

export function savePinnedProjects(
  storage: { setItem(key: string, value: string): void } | null | undefined,
  ids: ReadonlySet<string>,
): void {
  if (!storage) return;
  try {
    storage.setItem(PINNED_PROJECTS_KEY, JSON.stringify(Array.from(ids)));
  } catch {
    // Restricted storage: pin selection stays session-only.
  }
}

export interface ProjectActivitySummary {
  rootCount: number;
  activeCount: number;
  attentionCount: number;
}

export function projectActivityCounts(
  projectThreads: readonly Thread[],
  live: Readonly<Record<string, ThreadLiveStatus | undefined>>,
  userQuestions?: Readonly<Record<string, UserQuestion[] | undefined>>,
  secretReqs?: Readonly<Record<string, SecretRequest[] | undefined>>,
): ProjectActivitySummary {
  let rootCount = 0;
  let activeCount = 0;
  let attentionCount = 0;

  for (const t of projectThreads) {
    // PR B: scheduled-run threads belong to the Scheduled section, not project activity.
    if (
      t.kind === "chat" ||
      t.kind === "tomte" ||
      t.kind === "scheduled" ||
      t.archived_at
    )
      continue;
    if (!t.parent_thread_id && !t.launched_by_thread_id) {
      rootCount += 1;
    }
    const liveSt = live[t.id];
    const hasHeld =
      Boolean(liveSt?.held) || (t.pending_decision_count ?? 0) > 0;
    const hasQuestion =
      Boolean(userQuestions?.[t.id]?.some((q) => q.status === "pending")) ||
      (t.pending_question_count ?? 0) > 0;
    const hasSecret =
      Boolean(secretReqs?.[t.id]?.some((s) => s.status === "pending")) ||
      (t.pending_secret_count ?? 0) > 0;
    const working =
      isThreadWorking(live as Record<string, ThreadLiveStatus>, t) ||
      t.subagent_status === "running" ||
      t.subagent_status === "queued" ||
      t.subagent_status === "held" ||
      t.subagent_status === "waiting";

    if (hasHeld || hasQuestion || hasSecret) {
      attentionCount += 1;
      activeCount += 1;
    } else if (working) {
      activeCount += 1;
    }
  }
  return { rootCount, activeCount, attentionCount };
}

export function threadActivityTimestampMs(
  t: Thread,
  liveSt?: ThreadLiveStatus,
): number {
  let latest = 0;
  const ext = t as Thread & {
    updated_at?: string | null;
    last_session_at?: string | null;
  };
  const candidates: Array<string | null | undefined> = [
    liveSt?.session?.started_at,
    t.session?.started_at,
    t.last_session_finished_at,
    ext.updated_at,
    ext.last_session_at,
    t.merged_at,
    t.created_at,
  ];
  for (const raw of candidates) {
    if (!raw) continue;
    const ms = Date.parse(raw);
    if (Number.isFinite(ms) && ms > latest) {
      latest = ms;
    }
  }
  return latest;
}

export function hasRecentProjectActivity(
  projectThreads: readonly Thread[],
  live: Readonly<Record<string, ThreadLiveStatus | undefined>>,
  nowMs: number = Date.now(),
  windowMs: number = ACTIVE_PROJECT_WINDOW_MS,
): boolean {
  const cutoff = nowMs - windowMs;
  for (const t of projectThreads) {
    if (
      t.kind === "chat" ||
      t.kind === "tomte" ||
      t.kind === "scheduled" ||
      t.archived_at
    )
      continue;
    const ts = threadActivityTimestampMs(t, live[t.id]);
    if (ts > 0 && ts >= cutoff) {
      return true;
    }
  }
  return false;
}

export function categorizeProjects(
  projects: readonly Project[],
  threads: Readonly<Record<string, Thread[]>>,
  live: Readonly<Record<string, ThreadLiveStatus | undefined>>,
  pinnedIds: ReadonlySet<string>,
  filterText: string,
  userQuestions?: Readonly<Record<string, UserQuestion[] | undefined>>,
  secretReqs?: Readonly<Record<string, SecretRequest[] | undefined>>,
  nowMs: number = Date.now(),
): { pinned: Project[]; active: Project[]; all: Project[] } {
  const query = filterText.trim().toLowerCase();
  const matches = (p: Project): boolean => {
    if (!query) return true;
    const name = projectDisplayName(p).toLowerCase();
    const path = (p.path ?? "").toLowerCase();
    const remote = (p.git_remote_url ?? "").toLowerCase();
    return name.includes(query) || path.includes(query) || remote.includes(query);
  };

  const pinned: Project[] = [];
  const active: Project[] = [];
  const all: Project[] = [];

  for (const p of projects) {
    if (!matches(p)) continue;
    if (pinnedIds.has(p.id)) {
      pinned.push(p);
      continue;
    }
    const pThreads = threads[p.id] ?? EMPTY_THREADS;
    const counts = projectActivityCounts(
      pThreads,
      live,
      userQuestions,
      secretReqs,
    );
    if (counts.activeCount > 0 || hasRecentProjectActivity(pThreads, live, nowMs)) {
      active.push(p);
    } else {
      all.push(p);
    }
  }
  return { pinned, active, all };
}

function AppInner() {
  const [projects, setProjects] = useState<Project[] | null>(null);
  // Sticky focus: boot from the persisted last selection (null until the
  // first data load validates it — see the restore effect below).
  const [selectedProject, setSelectedProject] = useState<string | null>(() =>
    loadLastProjectId(localStorage),
  );
  const [threads, setThreads] = useState<Record<string, Thread[]>>({});
  // True once the first full load (projects and every project's threads)
  // has settled. A deep link can only be judged missing after that.
  const [loaded, setLoaded] = useState(false);
  // True only when the LATEST refreshAll completed with zero per-project
  // thread-list errors: a transient failure for one project must never be
  // read as "those threads are gone" by the tile pruner.
  const [threadsCleanLoaded, setThreadsCleanLoaded] = useState(false);
  const [selectedThread, setSelectedThread] = useState<string | null>(() =>
    loadLastThreadId(localStorage),
  );
  const [banner, setBanner] = useState<string | null>(null);
  // The server's environment banner (HIRDFORGE_WORKBENCH_ENV_BANNER, e.g.
  // "STAGING"), read once from /health: the amber top banner that keeps a
  // staging tab from being mistaken for prod. Null (the prod default)
  // renders nothing.
  const [envBanner, setEnvBanner] = useState<string | null>(null);
  const [envBannerSha, setEnvBannerSha] = useState<string | null>(null);
  // The server build commit at page boot (baseline) and the commit the server
  // reports after an update (drives the "reload" banner). Null = unknown /
  // not yet detected.
  const bootCommitRef = useRef<string | null>(null);
  const [serverUpdateCommit, setServerUpdateCommit] = useState<string | null>(
    null,
  );
  // A browser (or a desktop window with no saved token) reached a server
  // that requires the access token. The form posts it once; the cookie
  // does the rest. The token is not kept in component state after submit.
  const [signedOut, setSignedOut] = useState(false);
  const [signInToken, setSignInToken] = useState("");
  const [signInBusy, setSignInBusy] = useState(false);
  // Wave A4 (Track A4): first-run wizard gate. Null until the one-shot setup
  // status probe settles; the wizard renders ONLY on an explicit
  // needs_setup === true — a 404, an error, or any other answer keeps the
  // existing app (and the Playwright tests) exactly as before.
  const [setupStatus, setSetupStatus] = useState<SetupStatus | null>(null);
  const [wizardDismissed, setWizardDismissed] = useState(false);
  const [providerWizardOpen, setProviderWizardOpen] = useState(false);
  const [modelNudgeDismissed, setModelNudgeDismissed] = useState(false);
  const [endpointsRefreshSignal, setEndpointsRefreshSignal] = useState(0);
  const [profileUser, setProfileUser] = useState<{
    username?: string;
    role?: string;
  } | null>(null);
  const profileAuthFetchedRef = useRef(false);
  const wizardAccountCreatedRef = useRef(false);
  const pairRedemptionRanRef = useRef(false);

  // GET /api/v1/setup/status is an explicitly pre-auth probe: it must run even
  // when /api/v1/* fails closed with 401 before the first owner exists (which
  // sets signedOut = true on OIDC / SecretKey / non-loopback servers).
  useEffect(() => {
    const ctrl = new AbortController();
    api
      .setupStatus({ signal: ctrl.signal })
      .then((st) => setSetupStatus(st ?? null))
      .catch(() => {
        // 404 / unreachable: no setup flow on this server — stay silent.
        setSetupStatus(null);
      });
    return () => ctrl.abort();
  }, []);

  // Wave A4: /pair#token=... redemption. Runs once on mount only when the
  // pathname is /pair so normal sessions do not import PhonePairingCard + qrcode.
  useEffect(() => {
    if (pairRedemptionRanRef.current) return;
    pairRedemptionRanRef.current = true;
    if (window.location.pathname !== "/pair") return;
    void import("./components/PhonePairingCard")
      .then((m) =>
        m.runPairRedemption(window.location, {
          replaceState: (state, unusedUrl, url) =>
            window.history.replaceState(state, unusedUrl, url),
          redeem: (token) => api.redeemPhonePairing(token),
          navigate: (url) => window.location.replace(url),
        }),
      )
      .catch(() => undefined);
  }, []);
  const live = useAllLiveStatus();
  const [loopTickByThread, setLoopTickByThread] = useState<
    Record<string, number>
  >({});
  const [gitTickByThread, setGitTickByThread] = useState<
    Record<string, number>
  >({});
  // The durable transcript per thread (Task 9.5): the reload source — the
  // WS ring stays live-tail only. And the connected endpoints for the
  // composer's pickers (Task 9.4 surface, Task 9.5 chrome).
  const [msgs, setMsgs] = useState<Record<string, MessagesResponse | null>>({});
  // P15 (D45): published visual artifacts per thread (hydrated on open & WS events).
  const [artifacts, setArtifacts] = useState<Record<string, VisualArtifact[]>>(
    {},
  );
  // P11-P14 operator surfaces (child tasks, linked PRs, schedules, secret requests).
  const [childTasks, setChildTasks] = useState<Record<string, ChildTask[]>>({});
  const [threadPulls, setThreadPulls] = useState<
    Record<string, ThreadPullsResponse>
  >({});
  const [secretReqs, setSecretReqs] = useState<Record<string, SecretRequest[]>>(
    {},
  );
  const [leasesByThread, setLeasesByThread] = useState<
    Record<string, TrustLease[]>
  >({});
  const [userQuestions, setUserQuestions] = useState<
    Record<string, UserQuestion[]>
  >({});
  const [threadSends, setThreadSends] = useState<
    Record<string, ThreadSendRecord[]>
  >({});
  const [scheduledTasks, setScheduledTasks] = useState<
    Record<string, ScheduledTask[]>
  >({});
  const selectedProjectRef = useRef<string | null>(null);
  useEffect(() => {
    selectedProjectRef.current = selectedProject;
    saveLastProjectId(localStorage, selectedProject);
  }, [selectedProject]);
  const selectedThreadRef = useRef<string | null>(selectedThread);
  useEffect(() => {
    // Keep the ref in lockstep during the commit phase too, so any callback
    // fired in the same commit window (escalate/promote navigation) reads the
    // fresh selection instead of the previous render's closure value.
    selectedThreadRef.current = selectedThread;
  }, [selectedThread]);
  useEffect(() => {
    saveLastThreadId(localStorage, selectedThread);
  }, [selectedThread]);
  const threadsRef = useRef<Record<string, Thread[]>>(threads);
  useEffect(() => {
    threadsRef.current = threads;
  }, [threads]);
  const [endpoints, setEndpoints] = useState<InferenceEndpoint[] | null>(null);
  // Installed harnesses (D40). The composer word stays hidden until more
  // than one comes back.
  const [harnesses, setHarnesses] = useState<HarnessInfo[] | null>(null);
  // Follow-ups typed while a turn runs. The server injects them between
  // model calls; the chip is the local copy until turn.steered or the next
  // turn picks the line up.
  const [queued, setQueued] = useState<Record<string, QueuedMessage[]>>({});
  // P20 (D50): collaborative inline browser tab status per thread.
  const [previewByThread, setPreviewByThread] = useState<
    Record<string, PreviewStatusResponse>
  >({});
  // Steers the server already injected. A fast turn can emit turn.steered
  // before the POST's 202 is applied; without this the chip would stick.

  // Rail dock (Task 9.6): left by default, persisted in localStorage. The
  // activity sidebar (Task 9.8) is a pull-out opposite the rail, closed by
  // default. Drag-reorder (Task 9.6) tracks the dragged project and the drop
  // target for the visual affordance.
  const [mode, setMode] = useState<WorkbenchMode>(() => {
    const parsed = parseModeHash(window.location.hash);
    return parsed.mode ?? loadSavedMode();
  });
  const [chats, setChats] = useState<ChatThread[]>([]);
  const [selectedChatId, setSelectedChatId] = useState<string | null>(() => {
    const parsed = parseModeHash(window.location.hash);
    return parsed.mode === "chat" ? parsed.threadId : null;
  });
  // Sticky focus: switchMode reads this ref (never the render closure) so a
  // late switchMode("chat") call can never bake a stale chat id into the hash.
  const selectedChatIdRef = useRef<string | null>(selectedChatId);
  selectedChatIdRef.current = selectedChatId;
  const [creatingChat, setCreatingChat] = useState(false);
  const [projectArtifacts, setProjectArtifacts] = useState<
    Record<string, VisualArtifact[]>
  >({});
  const [designStageKind, setDesignStageKind] = useState<"mockup" | "live">(
    "mockup",
  );
  const [designArtifactId, setDesignArtifactId] = useState<string | null>(
    () => {
      const parsed = parseModeHash(window.location.hash);
      return parsed.mode === "design" ? parsed.artifactId : null;
    },
  );
  const [designDraftSeed, setDesignDraftSeed] = useState<string | undefined>(
    undefined,
  );
  const mockupSeedCounterRef = useRef(0);
  const [approvedDesignArtifact, setApprovedDesignArtifact] =
    useState<VisualArtifact | null>(null);
  const [tomtes, setTomtes] = useState<TomteRecord[]>([]);
  // True once /api/v1/tomtes has resolved at least once: until then `tomtes`
  // is the pre-load empty array, and stage pruning against it would wipe the
  // persisted wb.tomteStage.v1 layout on every page load (Bug 1).
  const [tomtesLoaded, setTomtesLoaded] = useState(false);
  const tomtesRef = useRef<TomteRecord[]>([]);
  useEffect(() => {
    tomtesRef.current = tomtes;
  }, [tomtes]);
  // PR B (Tomte isolation): synchronous lookups for the thread-navigation
  // guards below — a ref so hash/jump handlers never read a stale closure.
  const tomteThreadIdsRef = useRef<Set<string>>(new Set());
  useEffect(() => {
    tomteThreadIdsRef.current = buildTomteThreadIds(tomtes);
  }, [tomtes]);
  const findTomteByThreadIdRef = useRef(
    (_tid: string): TomteRecord | null => null,
  );
  findTomteByThreadIdRef.current = (tid: string): TomteRecord | null =>
    tomtesRef.current.find((x) => x.thread_id === tid) ?? null;
  // Sticky focus: the URL hash `#tomte/<id>` wins first, then the persisted
  // wb.lastTomteId, so a reload without a hash keeps the operator's Tomte.
  const [selectedTomteId, setSelectedTomteId] = useState<string | null>(() => {
    const parsed = parseModeHash(window.location.hash);
    if (parsed.mode === "tomte" && parsed.tomteId) return parsed.tomteId;
    return loadLastTomteId(localStorage);
  });
  const selectedTomteIdRef = useRef<string | null>(selectedTomteId);
  useEffect(() => {
    selectedTomteIdRef.current = selectedTomteId;
    saveLastTomteId(localStorage, selectedTomteId);
  }, [selectedTomteId]);
  const [tomteDetail, setTomteDetail] = useState<TomteDetailResponse | null>(
    null,
  );
  const [tomteDetailLoading, setTomteDetailLoading] = useState(false);
  const [tomteCreateOpen, setTomteCreateOpen] = useState(false);
  const tomteDetailGenRef = useRef(0);
  const tomtesGenRef = useRef(0);
  // Hoisted Tomte Stage state (single App-owned owner of wb.tomteStage.v1)
  // so threadIdsKey can stream every staged Tomte's backing thread live.
  const [tomteStage, setTomteStage] = useState<TomteStageState>(() => {
    const loadedStage = loadTomteStageState();
    return selectedTomteId !== null && loadedStage.stageIds.includes(selectedTomteId)
      ? focusStageTomte(loadedStage, selectedTomteId)
      : loadedStage;
  });
  const tomteStageRef = useRef<TomteStageState>(tomteStage);
  tomteStageRef.current = tomteStage;
  const prevTomteAttentionRef = useRef<Record<string, number>>({});

  const [railDock, setRailDock] = useState<RailDock>(() => loadRailDock(localStorage));
  const [dockOpen, setDockOpen] = useState(false);
  const dockWrapRef = useRef<HTMLDivElement | null>(null);
  useEffect(() => {
    if (!dockOpen) return;
    const onDown = (ev: MouseEvent): void => {
      const t = ev.target;
      if (
        dockWrapRef.current &&
        t instanceof Node &&
        !dockWrapRef.current.contains(t)
      ) {
        setDockOpen(false);
      }
    };
    const onKey = (ev: KeyboardEvent): void => {
      if (ev.key === "Escape") {
        setDockOpen(false);
      }
    };
    document.addEventListener("mousedown", onDown);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("mousedown", onDown);
      document.removeEventListener("keydown", onKey);
    };
  }, [dockOpen]);
  const [rightRailOpen, setRightRailOpen] = useState<boolean>(() =>
    loadRightRailOpen(
      typeof localStorage !== "undefined" ? localStorage : null,
    ),
  );
  const toggleRightRail = useCallback((): void => {
    setRightRailOpen((prev) => {
      const next = !prev;
      saveRightRailOpen(
        typeof localStorage !== "undefined" ? localStorage : null,
        next,
      );
      return next;
    });
  }, []);
  // When the right rail is closed (not mounted yet), listen for `]` here so
  // the hotkey opens and lazy-loads RightRailDrawer on demand. Once mounted,
  // RightRailDrawer owns its own `]` listener.
  useEffect(() => {
    if (rightRailOpen) return;
    const onKeyDown = (ev: KeyboardEvent): void => {
      if (shouldHandleDrawerHotkey(ev)) {
        ev.preventDefault();
        toggleRightRail();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [rightRailOpen, toggleRightRail]);
  const [projectFilter, setProjectFilter] = useState("");
  const [pinnedProjects, setPinnedProjects] = useState<Set<string>>(() =>
    loadPinnedProjects(
      typeof localStorage !== "undefined" ? localStorage : null,
    ),
  );
  useEffect(() => {
    savePinnedProjects(
      typeof localStorage !== "undefined" ? localStorage : null,
      pinnedProjects,
    );
  }, [pinnedProjects]);
  const [allProjectsCollapsed, setAllProjectsCollapsed] = useState<boolean>(() =>
    loadAllProjectsCollapsed(
      typeof localStorage !== "undefined" ? localStorage : null,
    ),
  );
  useEffect(() => {
    saveAllProjectsCollapsed(
      typeof localStorage !== "undefined" ? localStorage : null,
      allProjectsCollapsed,
    );
  }, [allProjectsCollapsed]);
  // PR B: every sidebar group (Pinned / Active / Scheduled / All Projects)
  // collapses independently, each persisted to its own localStorage key.
  const [pinnedProjectsCollapsed, setPinnedProjectsCollapsed] =
    useState<boolean>(() =>
      loadGroupCollapsed(
        "pinned",
        typeof localStorage !== "undefined" ? localStorage : null,
      ),
    );
  useEffect(() => {
    saveGroupCollapsed(
      typeof localStorage !== "undefined" ? localStorage : null,
      "pinned",
      pinnedProjectsCollapsed,
    );
  }, [pinnedProjectsCollapsed]);
  const [activeProjectsCollapsed, setActiveProjectsCollapsed] =
    useState<boolean>(() =>
      loadGroupCollapsed(
        "active",
        typeof localStorage !== "undefined" ? localStorage : null,
      ),
    );
  useEffect(() => {
    saveGroupCollapsed(
      typeof localStorage !== "undefined" ? localStorage : null,
      "active",
      activeProjectsCollapsed,
    );
  }, [activeProjectsCollapsed]);
  const [scheduledSectionCollapsedPref, setScheduledSectionCollapsed] =
    useState<boolean>(() =>
      loadGroupCollapsed(
        "scheduled",
        typeof localStorage !== "undefined" ? localStorage : null,
      ),
    );
  useEffect(() => {
    saveGroupCollapsed(
      typeof localStorage !== "undefined" ? localStorage : null,
      "scheduled",
      scheduledSectionCollapsedPref,
    );
  }, [scheduledSectionCollapsedPref]);
  const togglePinProject = useCallback((projectId: string): void => {
    setPinnedProjects((prev) => {
      const next = new Set(prev);
      if (next.has(projectId)) next.delete(projectId);
      else next.add(projectId);
      return next;
    });
  }, []);
  const [expandedProjects, setExpandedProjects] = useState<Set<string>>(
    () => new Set(),
  );
  const [collapsedProjects, setCollapsedProjects] = useState<Set<string>>(
    () => new Set(),
  );
  useEffect(() => {
    if (!selectedProject) return;
    setCollapsedProjects((prev) => {
      if (!prev.has(selectedProject)) return prev;
      const next = new Set(prev);
      next.delete(selectedProject);
      return next;
    });
    setExpandedProjects((prev) => {
      if (prev.has(selectedProject)) return prev;
      const next = new Set(prev);
      next.add(selectedProject);
      return next;
    });
  }, [selectedProject]);

  // --- Multi-Stream Autotile Cockpit (Wave 2) ------------------------------
  // Hydrated from localStorage; persisted on every change. Tiled mode needs
  // two or more tiles and only exists in the Projects workspace.
  const [autotile, setAutotile] = useState<AutotileState>(() =>
    loadAutotileState(),
  );
  useEffect(() => {
    saveAutotileState(autotile);
  }, [autotile]);
  const isTiledMode = mode === "projects" && autotile.tileIds.length >= 2;
  // One-shot flash when the operator aims at an existing tile from the rail.
  const [flashTileId, setFlashTileId] = useState<string | null>(null);
  const flashTimerRef = useRef<number | null>(null);
  const lastFlashAtRef = useRef<Record<string, number>>({});
  // Drop-target affordance on <main> while a sidebar thread hovers it in
  // single-stream mode.
  const [autotileMainDragOver, setAutotileMainDragOver] = useState(false);
  // Same affordance on <main> while a rail Tomte hovers it outside tiled mode.
  const [tomteMainDragOver, setTomteMainDragOver] = useState(false);
  const autotileDragRef = useRef<string | null>(null);
  // Fallback carrier for the RH-rail → stage Tomte drag: a synthetic drop (or
  // a browser that strips a rejected dataTransfer) still lands on the right
  // Tomte, so the stage never drops empty.
  const tomteStageDragRef = useRef<string | null>(null);
  // Per-thread auto-focus signal bookkeeping: one monotonic counter feeds
  // alertSeq/finishedSeq so pickAutoFocusTarget's watermarks stay exact
  // across tiles.
  const autotileSeqCounterRef = useRef(0);
  const [autotileRecs, setAutotileRecs] = useState<
    Record<string, ThreadAutotileSignals>
  >({});
  const prevAutotileLiveRef = useRef<
    Record<string, { hasAlert: boolean; running: boolean }>
  >({});
  const handledSeqsRef = useRef({ alertSeq: 0, finishedSeq: 0 });
  const lastTypedAtRef = useRef<Record<string, number>>({});
  const autotileFocusedIdRef = useRef<string | null>(null);
  // Bumped on every composer keystroke and send: the panes' hasDraft flag is
  // computed in a useMemo, so this counter is what keeps the focused tile's
  // "draft saved" chip fresh while the operator types.
  const [draftRev, setDraftRev] = useState(0);
  const [dragProject, setDragProject] = useState<string | null>(null);
  const [dragOver, setDragOver] = useState<string | null>(null);
  // The dragged id in a ref (not just state): the drop handler must read the
  // id set by dragstart even when the two fire in the same tick (a fast drag,
  // or a test's synchronous event sequence) before React re-renders the
  // closure. State drives the visual; the ref drives the logic.
  const dragProjectRef = useRef<string | null>(null);

  // Create-project follow-up: the server's D4 conflict tells us the path is
  // not a git repo, so the operator chooses git-init or read-only.
  const [gitChoice, setGitChoice] = useState<string | null>(null);
  const [gitChoiceModel, setGitChoiceModel] = useState("");
  const [gitChoiceEndpointId, setGitChoiceEndpointId] = useState<
    string | undefined
  >(undefined);
  const [gitChoiceError, setGitChoiceError] = useState<string | null>(null);
  const [gitChoiceSubmitting, setGitChoiceSubmitting] = useState(false);
  const [projectSubmitting, setProjectSubmitting] = useState(false);
  // Add-project and new-thread are icon buttons. The form opens as a dialog,
  // not a block that lives in the rail.
  const [railForm, setRailForm] = useState<null | "project" | "thread">(null);
  const [projectSettingsId, setProjectSettingsId] = useState<string | null>(
    null,
  );
  // Archived threads sit at the bottom of the rail. Collapsed by default on
  // every load until the operator expands the section.
  const [settledOpen, setSettledOpen] = useState(false);
  // Failed subagents explicitly dismissed from the active sidebar (non-destructive).
  const [dismissedFailedSubagents, setDismissedFailedSubagents] = useState<
    Set<string>
  >(loadDismissedFailedSubagents);
  useEffect(() => {
    saveDismissedFailedSubagents(dismissedFailedSubagents);
  }, [dismissedFailedSubagents]);
  const dismissFailedSubagent = useCallback((id: string): void => {
    setDismissedFailedSubagents((prev) => {
      if (prev.has(id)) return prev;
      const next = new Set(prev);
      next.add(id);
      return next;
    });
  }, []);
  // Archived projects in the Archived section, expanded to show threads.
  const [openArchived, setOpenArchived] = useState<string[]>([]);
  // The thread switcher (Ctrl/⌘+K) and, at phone width, the rail drawer.
  const [paletteOpen, setPaletteOpen] = useState(false);
  // Git/PR verbs picked in the command bar queue a panel request that the
  // thread screen (where those panels live) forwards once it is mounted.
  const [palettePanelRequest, setPalettePanelRequest] = useState<
    null | "git" | "prs"
  >(null);
  // Scheduled-task rows in the rail can ask the project's thread screen to
  // open its Schedules side panel (unbound tasks land on Schedules, not a
  // stale bound thread).
  const [schedulesPanelRequest, setSchedulesPanelRequest] = useState<
    null | { projectId: string; nonce: number }
  >(null);
  const [gitReviewRequest, setGitReviewRequest] = useState<
    null | { threadId: string; file?: string; nonce: number }
  >(null);
  const gitReviewNonceRef = useRef(0);
  // Pending `Ask ↗` composer insertion bound to its originating threadId so
  // switching threads or remounting tiled composers can never contaminate
  // another thread's draft. Cleared via handleConsumeComposerInsert once applied.
  const {
    enqueueInsert: handleAskCode,
    consumeInsert: handleConsumeComposerInsert,
    insertForThread,
  } = useComposerInsertQueue();
  const [railDrawer, setRailDrawer] = useState(false);
  // Desktop rail collapse (Wave 3B): the top bar's ☰ hides the rail so the
  // workspace takes the full width. Phone width always uses the drawer.
  const [railCollapsed, setRailCollapsed] = useState(false);
  const isPhone = useIsPhone();
  useEffect(() => {
    setRailDrawer(false);
  }, [selectedThread]);
  useEffect(() => {
    const onKey = (ev: KeyboardEvent): void => {
      if (
        (ev.metaKey || ev.ctrlKey) &&
        !ev.altKey &&
        !ev.shiftKey &&
        ev.key.toLowerCase() === "k"
      ) {
        ev.preventDefault();
        setPaletteOpen((o) => !o);
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, []);

  // The settings screen (Task 7.3): a hash route the shell can drive
  // (#settings). The deep-link route (Task 7.5) extends this.
  const [hash, setHash] = useState<string>(() => window.location.hash);
  useEffect(() => {
    const onHash = (): void => setHash(window.location.hash);
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);
  // The environment banner (HIRDFORGE_WORKBENCH_ENV_BANNER, e.g. "STAGING"),
  // read once from /health. Non-empty → the amber top banner; unset →
  // nothing (the prod default). The same probe captures the server's build
  // commit at page boot — the baseline the server-update banner compares
  // against.
  useEffect(() => {
    let cancelled = false;
    fetch("/health")
      .then((r) => (r.ok ? r.json() : null))
      .then((d) => {
        if (cancelled || d === null) return;
        if (typeof d.env_banner === "string" && d.env_banner !== "") {
          setEnvBanner(d.env_banner);
        }
        if (typeof d.commit === "string" && d.commit.length > 0) {
          setEnvBannerSha(d.commit.slice(0, 7));
          bootCommitRef.current = d.commit;
        }
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, []);

  // Server-update detection: the server may be restarted/upgraded while this
  // tab stays open. On window focus and every 60s while visible, re-probe
  // /health (lightweight, unauthenticated); a different non-empty commit than
  // the one captured at boot raises the "reload to load the latest UI" banner.
  // Never auto-reloads — the operator decides when the page reloads.
  useEffect(() => {
    const probe = (): void => {
      fetch("/health")
        .then((r) => (r.ok ? r.json() : null))
        .then((d) => {
          if (d === null) return;
          const c = d.commit;
          if (
            typeof c !== "string" ||
            c === "" ||
            c === bootCommitRef.current
          ) {
            return;
          }
          if (bootCommitRef.current === null) {
            // Boot never captured a commit; this is the first baseline.
            bootCommitRef.current = c;
            return;
          }
          setServerUpdateCommit(c);
        })
        .catch(() => {});
    };
    const onFocus = (): void => {
      if (document.visibilityState === "visible") probe();
    };
    const onVis = (): void => {
      if (document.visibilityState === "visible") probe();
    };
    window.addEventListener("focus", onFocus);
    document.addEventListener("visibilitychange", onVis);
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") probe();
    }, 60_000);
    return () => {
      window.removeEventListener("focus", onFocus);
      document.removeEventListener("visibilitychange", onVis);
      window.clearInterval(timer);
    };
  }, []);

  // Deep link (Task 7.5): #thread/<id> (optionally ?project=<pid>) is a
  // one-shot navigation the shell drives (a deep link, or the notification
  // click). The app selects the thread and its project, then clears the hash
  // (the route does not pin the selection; re-driving the same link works).
  // A thread that is not in the loaded data once the load has settled is a
  // loud banner — never a silent no-op.
  const deepLinkApplied = useRef<string | null>(null);
  useEffect(() => {
    const m = hash.match(/^#thread\/([^/?]+)(?:\?project=([^/?&]+))?$/);
    if (!m) {
      deepLinkApplied.current = null;
      return;
    }
    if (deepLinkApplied.current === hash) return;
    const tid = decodeURIComponent(m[1]);
    const pid = m[2] ? decodeURIComponent(m[2]) : null;
    let found: { pid: string; tid: string } | null = null;
    if (pid && threads[pid]) {
      if (threads[pid].some((t) => t.id === tid)) found = { pid, tid };
    }
    if (!found) {
      for (const [p, ts] of Object.entries(threads)) {
        if (ts.some((t) => t.id === tid)) {
          found = { pid: p, tid };
          break;
        }
      }
    }
    const foundThread = found
      ? (threads[found.pid] ?? []).find((t) => t.id === found.tid)
      : undefined;
    // Deep-link Tomtes isolation: a #thread/<id> that resolves to a Tomte
    // (roster match OR kind === "tomte") must land in Tomtes mode — never
    // stranded inside an invisible Tomte thread in Projects.
    if (found) {
      const linkedTomte = findTomteByThreadIdRef.current(found.tid);
      if (linkedTomte || foundThread?.kind === "tomte") {
        deepLinkApplied.current = hash;
        setBanner(null);
        window.location.hash = ""; // one-shot: clear the route
        if (linkedTomte) {
          setSelectedTomteId(linkedTomte.id);
          switchModeRef.current("tomte", { tomteId: linkedTomte.id });
        } else {
          setMode("tomte");
          saveMode("tomte");
        }
        return;
      }
      deepLinkApplied.current = hash;
      setMode("projects");
      saveMode("projects");
      setSelectedProject(found.pid);
      setSelectedThread(found.tid);
      setBanner(null);
      window.location.hash = ""; // one-shot: clear the route
    } else if (loaded) {
      // The load has settled and the thread is not there: loud.
      deepLinkApplied.current = hash;
      setBanner(`deep link: thread ${tid} was not found`);
      window.location.hash = "";
    }
    // else: still loading — the effect re-runs when the data arrives.
  }, [hash, threads, loaded]);

  const appliedModeHashRef = useRef<string | null>(null);
  useEffect(() => {
    if (!hash || /^#thread\//.test(hash)) {
      appliedModeHashRef.current = null;
      return;
    }
    const parsed = parseModeHash(hash);
    if (parsed.settings || parsed.mode === null) return;
    if (appliedModeHashRef.current === hash) return;
    setMode(parsed.mode);
    saveMode(parsed.mode);
    if (parsed.mode === "chat") {
      if (parsed.threadId) setSelectedChatId(parsed.threadId);
      appliedModeHashRef.current = hash;
    } else if (parsed.mode === "tomte") {
        // Sticky focus: the hash `#tomte/<id>` always wins; without an id in
        // the hash the current/saved selection is kept untouched (never reset
        // to null here — a later effect only ever falls back via
        // reconcileSelectedTomte when the id is not in the live list).
        if (parsed.tomteId) setSelectedTomteId(parsed.tomteId);
        appliedModeHashRef.current = hash;
    } else if (parsed.mode === "design") {
      if (parsed.artifactId) {
        setDesignArtifactId(parsed.artifactId);
        setDesignStageKind("mockup");
      }
      if (!parsed.threadId) {
        appliedModeHashRef.current = hash;
      } else {
        for (const [pid, list] of Object.entries(threads)) {
          if (list.some((t) => t.id === parsed.threadId)) {
            setSelectedProject(pid);
            setSelectedThread(parsed.threadId);
            appliedModeHashRef.current = hash;
            break;
          }
        }
      }
    } else if (parsed.mode === "projects") {
      if (!parsed.threadId) {
        appliedModeHashRef.current = hash;
      } else {
        for (const [pid, list] of Object.entries(threads)) {
          if (list.some((t) => t.id === parsed.threadId)) {
            // Tomtes isolation: a #projects/<tomteThread> route lands in
            // Tomtes mode instead of stranding the operator on a Tomte thread.
            const routed = list.find((t) => t.id === parsed.threadId);
            const linkedTomte = findTomteByThreadIdRef.current(
              parsed.threadId,
            );
            if (linkedTomte || routed?.kind === "tomte") {
              if (linkedTomte) {
                setSelectedTomteId(linkedTomte.id);
                setMode("tomte");
                saveMode("tomte");
              }
              appliedModeHashRef.current = hash;
              break;
            }
            setSelectedProject(pid);
            setSelectedThread(parsed.threadId);
            appliedModeHashRef.current = hash;
            break;
          }
        }
      }
    }
  }, [hash, threads]);

  // Keep the URL hash cleanly synced to the selected Tomte in Tomtes mode
  // via history.replaceState (no hashchange loop, no stale #tomte/<prev>
  // snap-back on thread updates). Never clobber #settings routes.
  useEffect(() => {
    if (
      mode !== "tomte" ||
      parseModeHash(hash).settings ||
      parseModeHash(window.location.hash).settings
    ) {
      return;
    }
    const nextHash = buildModeHash("tomte", { tomteId: selectedTomteId });
    if (window.location.hash !== nextHash) {
      window.history.replaceState(
        null,
        "",
        `${window.location.pathname}${window.location.search}${nextHash}`,
      );
      appliedModeHashRef.current = nextHash;
      setHash(nextHash);
    }
  }, [mode, selectedTomteId, hash]);

  const switchMode = useCallback(
    (
      next: WorkbenchMode,
      opts?: {
        threadId?: string | null;
        tomteId?: string | null;
        artifactId?: string | null;
      },
    ): void => {
      setMode(next);
      saveMode(next);
      setDockOpen(false);
      setRailDrawer(false);
      if (next === "projects") {
        // Sticky focus: match chat/design/tomte — only an explicit opts
        // threadId moves the selection; switching INTO projects never drops
        // the currently selected thread. Read the ref (not the closure) so a
        // late switchMode call after setSelectedThread never writes a stale
        // #thread/<old> that would bounce focus back via the hash effect.
        window.location.hash = buildModeHash("projects", {
          threadId:
            opts?.threadId !== undefined
              ? opts.threadId
              : selectedThreadRef.current,
        });
      } else if (next === "chat") {
        window.location.hash = buildModeHash("chat", {
          threadId:
            opts?.threadId !== undefined
              ? opts.threadId
              : selectedChatIdRef.current,
        });
      } else if (next === "design") {
        window.location.hash = buildModeHash("design", {
          threadId:
            opts?.threadId !== undefined
              ? opts.threadId
              : selectedThreadRef.current,
          artifactId:
            opts?.artifactId !== undefined ? opts.artifactId : designArtifactId,
        });
      } else {
        window.location.hash = buildModeHash("tomte", {
          tomteId:
            opts?.tomteId !== undefined
              ? opts.tomteId
              : selectedTomteIdRef.current,
        });
      }
    },
    [selectedChatId, designArtifactId],
  );
  const switchModeRef = useRef(switchMode);
  switchModeRef.current = switchMode;

  useEffect(() => {
    const onAltKey = (ev: KeyboardEvent): void => {
      const targetMode = modeForAltKey(ev);
      if (targetMode !== null) {
        ev.preventDefault();
        switchModeRef.current(targetMode);
      }
    };
    document.addEventListener("keydown", onAltKey);
    return () => document.removeEventListener("keydown", onAltKey);
  }, []);

  // The command bar's verb handler (P1-9): one place that maps a palette
  // action id to the shell behavior. Everything here closes the palette first
  // (the caller does), so state transitions are the only work left.
  const handleNewChatRef = useRef<() => Promise<void>>(async () => {});
  const handlePaletteAction = useCallback(
    (actionId: string): void => {
      dispatchPaletteAction(actionId, {
        switchMode,
        openNewThread: () => setRailForm("thread"),
        createNewChat: () => {
          void handleNewChatRef.current();
        },
        openNewTomte: () => {
          window.location.hash = "#tomte";
        },
        toggleTheme: () => {
          saveTheme(effectiveTheme() === "dark" ? "light" : "dark");
        },
        openSettings: () => {
          window.location.hash = "#settings";
        },
        openGit: () => setPalettePanelRequest("git"),
        openPrs: () => setPalettePanelRequest("prs"),
      });
    },
    [switchMode],
  );

  const streamsRef = useRef<Map<string, ThreadStream>>(new Map());
  const connectedStreamsRef = useRef<Set<string>>(new Set());
  const [wsConnectedCount, setWsConnectedCount] = useState(0);
  const wsConnected = wsConnectedCount > 0;
  const chatsLoadedRef = useRef(false);
  const chatsGenRef = useRef(0);
  const queuedRef = useRef<Record<string, QueuedMessage[]>>({});
  queuedRef.current = queued;
  const autotileTileIdsRef = useRef<Set<string>>(new Set());
  autotileTileIdsRef.current = isTiledMode
    ? new Set(autotile.tileIds)
    : new Set();

  // Thread titles, by a ref (not state): the notification hook needs them
  // inside applyFrame's closure, and adding `threads` as a dep would churn
  // the per-thread stream effect.
  const threadTitlesRef = useRef<Record<string, string>>({});

  // True while the banner on screen was raised by a background thread-list
  // refresh. Only such a banner may be cleared by the next refresh that
  // succeeds: a refresh fires on every stream event, and it must not wipe
  // the error from a merge or send the operator has not read yet.
  const refreshBannerRef = useRef(false);

  const fail = useCallback((e: unknown): void => {
    if (isAbortError(e)) return;
    refreshBannerRef.current = false;
    if (e instanceof ApiError && e.code === "unauthorized") {
      setSignedOut(true);
      setBanner(null);
      return;
    }
    setBanner(e instanceof Error ? e.message : String(e));
  }, []);

  // Wave 3.7 QA (Track Q3): the Sign out button in Settings → Account &
  // Security. The api.logout() call itself lives in the section; this drops
  // the SPA onto SignInView and re-probes setup status so the sign-in page
  // renders cleanly without a reload.
  const handleAccountSignedOut = useCallback(async (): Promise<void> => {
    setSignedOut(true);
    setProfileUser(null);
    profileAuthFetchedRef.current = false;
    wizardAccountCreatedRef.current = false;
    setBanner(null);
    window.location.hash = "";
    try {
      const st = await api.setupStatus();
      if (st) setSetupStatus(st);
    } catch {
      // Pre-auth probe is allowed to fail silently, same as the mount effect.
    }
  }, []);

  const accountSignedIn =
    !signedOut &&
    setupStatus !== null &&
    setupStatus.auth_mode !== "loopback";

  const handleProfileMenuOpen = useCallback((): void => {
    if (!accountSignedIn || profileAuthFetchedRef.current) return;
    if (profileUser?.username) return;
    profileAuthFetchedRef.current = true;
    void api
      .authMe()
      .then((me) => {
        if (me?.authenticated && (me.username || me.role)) {
          setProfileUser({
            ...(me.username ? { username: me.username } : {}),
            ...(me.role ? { role: me.role } : {}),
          });
        }
      })
      .catch(() => {
        // Degrade gracefully to "Signed in" / "Account" without raising a banner.
      });
  }, [accountSignedIn, profileUser]);

  const handleTopBarSignOut = useCallback(async (): Promise<void> => {
    try {
      await api.logout();
    } catch {
      // Even if server logout fails (expired/revoked session), clear client view.
    }
    await handleAccountSignedOut();
  }, [handleAccountSignedOut]);

  // Native notifications (7.4): ask the shell to raise the OS notification.
  // No bridge (plain browser) → no OS channel exists here; the in-page
  // held/done UI is unchanged either way.
  const notifyDesktop = (payload: {
    kind: "held_step" | "done" | "error";
    threadId: string;
    detail?: string;
  }): void => {
    const bridge = window.workbenchDesktop;
    if (bridge?.notify) {
      bridge.notify({
        ...payload,
        title: threadTitlesRef.current[payload.threadId],
      });
    }
  };

  const threadsGenRef = useRef<Record<string, number>>({});

  const refreshThreads = useCallback(
    async (projectId: string): Promise<void> => {
      const gen = (threadsGenRef.current[projectId] ?? 0) + 1;
      threadsGenRef.current[projectId] = gen;
      try {
        const list = await api.listThreads(projectId);
        if ((threadsGenRef.current[projectId] ?? 0) !== gen) {
          return;
        }
        setThreads((m) => ({ ...m, [projectId]: list }));
        for (const t of list) threadTitlesRef.current[t.id] = threadDisplayTitle(t);
        // If a previously dismissed failed subagent starts running/queued again,
        // clear its dismissal so any subsequent failure surfaces loudly.
        setDismissedFailedSubagents((prev) => {
          if (prev.size === 0) return prev;
          let changed = false;
          const next = new Set(prev);
          for (const t of list) {
            if (
              next.has(t.id) &&
              (t.subagent_status === "running" ||
                t.subagent_status === "queued" ||
                (t.session !== null &&
                  t.session.status !== "finished" &&
                  t.session.status !== "error" &&
                  t.session.status !== "cancelled"))
            ) {
              next.delete(t.id);
              changed = true;
            }
          }
          return changed ? next : prev;
        });
        // Seed the rail's live/held state from the REST snapshot (the stream
        // takes over from here; both are the same server truth).
        liveStore.seedSessions(list);
        if (refreshBannerRef.current) {
          refreshBannerRef.current = false;
          setBanner(null);
        }
      } catch (e) {
        fail(e);
        refreshBannerRef.current = true;
      }
    },
    [fail],
  );

  const msgsGenRef = useRef<Record<string, number>>({});

  // Durable transcript hydration (Task 9.5): GET .../messages is the reload
  // source — the WS ring stays live-tail only. Called on select, after a
  // send (so the turn's user message lands immediately), and on the
  // terminal frame (so the finished turn moves into the durable list).
  // A per-thread generation counter ensures an older in-flight GET never
  // clobbers a newer optimistic send or fresher hydration.
  const refreshMessages = useCallback(
    async (
      tid: string,
      signal?: AbortSignal,
    ): Promise<MessagesResponse | null> => {
      const gen = (msgsGenRef.current[tid] ?? 0) + 1;
      msgsGenRef.current[tid] = gen;
      try {
        const view = await api.listMessages(
          tid,
          signal ? { signal } : undefined,
        );
        if ((msgsGenRef.current[tid] ?? 0) === gen) {
          setMsgs((m) =>
            setCappedMsgs(m, tid, view, selectedThreadRef.current),
          );
        }
        return view;
      } catch (e) {
        if (!isAbortError(e)) fail(e);
        return null;
      }
    },
    [fail],
  );

  const refreshArtifacts = useCallback(
    async (
      tid: string,
      signal?: AbortSignal,
    ): Promise<VisualArtifact[] | null> => {
      try {
        const list = await api.listArtifacts(
          tid,
          signal ? { signal } : undefined,
        );
        setArtifacts((m) => ({ ...m, [tid]: list }));
        return list;
      } catch (e) {
        if (!isAbortError(e)) fail(e);
        return null;
      }
    },
    [fail],
  );

  const deleteArtifact = useCallback(
    async (tid: string, artifactId: string): Promise<void> => {
      try {
        await api.deleteArtifact(tid, artifactId);
        artifactHtmlCache.delete(artifactId);
        setArtifacts((m) => ({
          ...m,
          [tid]: (m[tid] ?? []).filter((a) => a.id !== artifactId),
        }));
      } catch (e) {
        fail(e);
      }
    },
    [fail],
  );

  // P11 (D41): child tasks hydration & operator cancel.
  const refreshChildTasks = useCallback(
    async (tid: string, signal?: AbortSignal): Promise<void> => {
      try {
        const res = await api.listThreadTasks(
          tid,
          signal ? { signal } : undefined,
        );
        setChildTasks((m) => ({ ...m, [tid]: res.tasks ?? [] }));
      } catch (e) {
        if (!isAbortError(e) && selectedThreadRef.current === tid) {
          fail(e);
        }
      }
    },
    [fail],
  );

  const cancelChildTask = useCallback(
    async (tid: string, taskId: string): Promise<void> => {
      try {
        await api.cancelThreadTask(tid, taskId);
        await refreshChildTasks(tid);
      } catch (e) {
        if (selectedThreadRef.current === tid) {
          fail(e);
        }
      }
    },
    [fail, refreshChildTasks],
  );

  const delegateChildTask = useCallback(
    async (tid: string, body: CreateThreadTaskRequest): Promise<void> => {
      try {
        await api.createThreadTask(tid, body);
        await refreshChildTasks(tid);
        const pid = selectedProjectRef.current;
        if (pid) {
          void refreshThreads(pid);
        }
      } catch (e) {
        if (selectedThreadRef.current === tid) {
          fail(e);
        }
        throw e;
      }
    },
    [fail, refreshChildTasks, refreshThreads],
  );

  // P12 (D42): linked PRs + thread attention state sync.
  const syncThreadAttention = useCallback(
    (
      tid: string,
      attentionState: "inbox" | "watching",
      watchedCount: number,
    ) => {
      setThreads((prev) => {
        let changed = false;
        const next: Record<string, Thread[]> = {};
        for (const [pid, list] of Object.entries(prev)) {
          const updated = list.map((t) => {
            if (t.id !== tid) return t;
            if (
              t.attention_state === attentionState &&
              t.watched_pr_count === watchedCount
            ) {
              return t;
            }
            changed = true;
            return {
              ...t,
              attention_state: attentionState,
              watched_pr_count: watchedCount,
            };
          });
          next[pid] = updated;
        }
        return changed ? next : prev;
      });
    },
    [],
  );

  const refreshThreadPulls = useCallback(
    async (tid: string, signal?: AbortSignal): Promise<void> => {
      try {
        const res = await api.listThreadPulls(
          tid,
          signal ? { signal } : undefined,
        );
        setThreadPulls((m) => ({ ...m, [tid]: res }));
        syncThreadAttention(tid, res.attention_state, res.watched_pr_count);
      } catch (e) {
        if (!isAbortError(e)) fail(e);
      }
    },
    [fail, syncThreadAttention],
  );

  const linkThreadPull = useCallback(
    async (tid: string, url: string): Promise<boolean> => {
      try {
        await api.linkThreadPull(tid, url);
        await refreshThreadPulls(tid);
        return true;
      } catch (e) {
        fail(e);
        return false;
      }
    },
    [fail, refreshThreadPulls],
  );

  const unlinkThreadPull = useCallback(
    async (tid: string, prId: string): Promise<void> => {
      try {
        await api.unlinkThreadPull(tid, prId);
        await refreshThreadPulls(tid);
      } catch (e) {
        fail(e);
      }
    },
    [fail, refreshThreadPulls],
  );

  const watchThreadPull = useCallback(
    async (tid: string, prId: string): Promise<void> => {
      try {
        await api.watchThreadPull(tid, prId);
        await refreshThreadPulls(tid);
      } catch (e) {
        fail(e);
      }
    },
    [fail, refreshThreadPulls],
  );

  const unwatchThreadPull = useCallback(
    async (tid: string, prId: string): Promise<void> => {
      try {
        await api.unwatchThreadPull(tid, prId);
        await refreshThreadPulls(tid);
      } catch (e) {
        fail(e);
      }
    },
    [fail, refreshThreadPulls],
  );

  // Stage F: inline PR actions (approve / request changes / merge / close).
  // The endpoint lives beside the watch routes in api.ts; api.ts itself is
  // owned elsewhere, so the path is built here with the same prefix and the
  // shell's bearer token rides the same bridge the api client uses.
  const runThreadPullAction = useCallback(
    async (
      tid: string,
      prId: string,
      action: PrActionKind,
      note?: string,
      opts?: { merge_method?: "merge" | "squash" | "rebase"; delete_branch?: boolean },
    ): Promise<void> => {
      const bridge = window.workbenchDesktop;
      const headers: Record<string, string> = {
        "Content-Type": "application/json",
      };
      if (bridge && typeof bridge.getToken === "function") {
        try {
          const token = await bridge.getToken();
          if (token) headers["Authorization"] = "Bearer " + token;
        } catch {
          // No bridge token (local mode): same-origin cookie auth.
        }
      }
      const body: Record<string, unknown> = { action };
      if (note !== undefined && note !== "") body.note = note;
      if (action === "merge") {
        if (opts?.merge_method) body.merge_method = opts.merge_method;
        if (opts?.delete_branch !== undefined) {
          body.delete_branch = opts.delete_branch;
        }
      }
      const resp = await fetch(prActionPath(tid, prId), {
        method: "POST",
        headers,
        body: JSON.stringify(body),
      });
      if (!resp.ok) {
        const text = await resp.text().catch(() => "");
        let detail = `HTTP ${resp.status}`;
        try {
          const parsed = JSON.parse(text) as { error?: string };
          if (parsed.error) detail = parsed.error;
        } catch {
          // keep the HTTP status detail
        }
        throw new Error(`PR ${action} failed: ${detail}`);
      }
      await refreshThreadPulls(tid);
    },
    [refreshThreadPulls],
  );

  // P14 (D43): secret handoff requests hydration, submit, and cancel.
  const refreshSecretRequests = useCallback(
    async (tid: string, signal?: AbortSignal): Promise<void> => {
      try {
        const res = await api.listSecretRequests(
          tid,
          signal ? { signal } : undefined,
        );
        setSecretReqs((m) => ({ ...m, [tid]: res.secret_requests ?? [] }));
      } catch (e) {
        if (!isAbortError(e)) fail(e);
      }
    },
    [fail],
  );

  // Wave 3.7: Worktree Trust Leases hydration + sequenced race-safe revocation.
  const leaseReqSeqRef = useRef<Record<string, number>>({});

  const refreshLeases = useCallback(
    async (tid: string, signal?: AbortSignal): Promise<void> => {
      const seq = beginLeaseFetch(leaseReqSeqRef.current, tid);
      try {
        const res = await api.listLeases(tid, signal ? { signal } : undefined);
        if (!shouldApplyLeaseFetch(leaseReqSeqRef.current, tid, seq)) {
          return;
        }
        const active = pruneExpiredLeases(res.leases ?? [], Date.now());
        setLeasesByThread((m) => ({ ...m, [tid]: active }));
      } catch (e) {
        if (!isAbortError(e)) fail(e);
      }
    },
    [fail],
  );

  const revokeLease = useCallback(
    async (tid: string, leaseId: string): Promise<void> => {
      // Bump sequence BEFORE awaiting DELETE so earlier in-flight listLeases
      // responses cannot resurrect the revoked lease.
      bumpLeaseSeq(leaseReqSeqRef.current, tid);
      setLeasesByThread((m) => ({
        ...m,
        [tid]: (m[tid] ?? []).filter((l) => l.id !== leaseId),
      }));
      try {
        await api.revokeLease(tid, leaseId);
        // Bump sequence AGAIN on DELETE success so any listLeases started
        // WHILE DELETE was in-flight is also discarded and cannot resurrect
        // the revoked lease.
        bumpLeaseSeq(leaseReqSeqRef.current, tid);
        setLeasesByThread((m) => ({
          ...m,
          [tid]: (m[tid] ?? []).filter((l) => l.id !== leaseId),
        }));
      } catch (e) {
        fail(e);
        void refreshLeases(tid);
      }
    },
    [fail, refreshLeases],
  );

  // Automatic TTL reconciliation: schedule a timer at the earliest active
  // lease's expires_at so expired pills clear immediately without waiting for
  // an incoming WS event.
  useEffect(() => {
    const delay = nextLeaseExpiryDelayMs(leasesByThread, Date.now());
    if (delay === null) return;
    const timer = window.setTimeout(() => {
      const { next, expiredThreadIds, changed } = pruneExpiredLeasesMap(
        leasesByThread,
        Date.now(),
      );
      if (changed) {
        setLeasesByThread(next);
        for (const tid of expiredThreadIds) {
          void refreshLeases(tid);
        }
      }
    }, delay + 50);
    return () => window.clearTimeout(timer);
  }, [leasesByThread, refreshLeases]);

  const submitSecretRequest = useCallback(
    async (tid: string, reqId: string, value: string): Promise<void> => {
      await api.submitSecretRequest(tid, reqId, value);
      await refreshSecretRequests(tid);
    },
    [refreshSecretRequests],
  );

  const cancelSecretRequest = useCallback(
    async (tid: string, reqId: string, reason?: string): Promise<void> => {
      await api.cancelSecretRequest(tid, reqId, reason);
      await refreshSecretRequests(tid);
    },
    [refreshSecretRequests],
  );

  // P16 (D46): durable pending user questions & cross-thread provenance hydration.
  const refreshQuestions = useCallback(
    async (tid: string, signal?: AbortSignal): Promise<void> => {
      try {
        const res = await api.listQuestions(
          tid,
          signal ? { signal } : undefined,
        );
        setUserQuestions((m) => ({ ...m, [tid]: res.questions ?? [] }));
      } catch (e) {
        if (!isAbortError(e)) fail(e);
      }
    },
    [fail],
  );

  const respondQuestion = useCallback(
    async (
      tid: string,
      qId: string,
      answers: Record<string, string | string[]>,
    ): Promise<void> => {
      await api.respondQuestion(tid, qId, answers);
      await refreshQuestions(tid);
      const pid = selectedProjectRef.current;
      if (pid) {
        void refreshThreads(pid);
      }
      for (const [tpid, list] of Object.entries(threadsRef.current)) {
        if (tpid !== pid && list.some((t) => t.id === tid)) {
          void refreshThreads(tpid);
          break;
        }
      }
    },
    [refreshQuestions, refreshThreads],
  );

  const cancelQuestion = useCallback(
    async (tid: string, qId: string, reason?: string): Promise<void> => {
      await api.cancelQuestion(tid, qId, reason);
      await refreshQuestions(tid);
      const pid = selectedProjectRef.current;
      if (pid) {
        void refreshThreads(pid);
      }
      for (const [tpid, list] of Object.entries(threadsRef.current)) {
        if (tpid !== pid && list.some((t) => t.id === tid)) {
          void refreshThreads(tpid);
          break;
        }
      }
    },
    [refreshQuestions, refreshThreads],
  );

  const refreshThreadSends = useCallback(
    async (tid: string, signal?: AbortSignal): Promise<void> => {
      try {
        const res = await api.listThreadSends(
          tid,
          signal ? { signal } : undefined,
        );
        setThreadSends((m) => ({ ...m, [tid]: res.sends ?? [] }));
      } catch (e) {
        if (!isAbortError(e)) fail(e);
      }
    },
    [fail],
  );

  const refreshPreview = useCallback(
    async (tid: string, signal?: AbortSignal): Promise<void> => {
      try {
        const st = await api.listPreviewTabs(
          tid,
          signal ? { signal } : undefined,
        );
        setPreviewByThread((m) => ({ ...m, [tid]: st }));
      } catch {
        // ignore transient preview status errors
      }
    },
    [],
  );

  const refreshQueue = useCallback(
    async (tid: string, signal?: AbortSignal): Promise<void> => {
      try {
        const res = await api.listQueue(tid, signal ? { signal } : undefined);
        setQueued((m) => ({ ...m, [tid]: res.items ?? [] }));
      } catch (e) {
        if (!isAbortError(e)) fail(e);
      }
    },
    [fail],
  );

  const editQueueItem = useCallback(
    async (tid: string, queueId: string, text: string): Promise<void> => {
      await api.editQueueItem(tid, queueId, text);
      await refreshQueue(tid);
    },
    [refreshQueue],
  );

  const cancelQueueItem = useCallback(
    async (tid: string, queueId: string): Promise<void> => {
      await api.cancelQueueItem(tid, queueId);
      await refreshQueue(tid);
    },
    [refreshQueue],
  );

  const reorderQueue = useCallback(
    async (tid: string, itemIds: string[]): Promise<void> => {
      const res = await api.reorderQueue(tid, itemIds);
      setQueued((m) => ({ ...m, [tid]: res.items ?? [] }));
    },
    [],
  );

  const promoteQueueItem = useCallback(
    async (tid: string, queueId: string): Promise<void> => {
      await api.promoteQueueItem(tid, queueId);
      await refreshQueue(tid);
    },
    [refreshQueue],
  );

  const jumpToThread = useCallback(
    (tid: string): void => {
      // Tomtes isolation: never strand a Tomte thread inside Projects.
      const linkedTomte = findTomteByThreadIdRef.current(tid);
      let kind: Thread["kind"] | undefined;
      for (const [pid, list] of Object.entries(threads)) {
        const hit = list.find((t) => t.id === tid);
        if (hit) {
          kind = hit.kind;
          if (pid !== selectedProjectRef.current) {
            setSelectedProject(pid);
          }
          break;
        }
      }
      if (linkedTomte) {
        setSelectedTomteId(linkedTomte.id);
        switchModeRef.current("tomte", { tomteId: linkedTomte.id });
        return;
      }
      if (kind === "tomte") {
        setMode("tomte");
        saveMode("tomte");
        return;
      }
      setSelectedThread(tid);
    },
    [threads],
  );

  // P13 (D44): project scheduled tasks hydration.
  const refreshScheduledTasks = useCallback(
    async (pid: string): Promise<void> => {
      try {
        const res = await api.listScheduledTasks(pid);
        setScheduledTasks((m) => ({ ...m, [pid]: res.scheduled_tasks ?? [] }));
      } catch (e) {
        fail(e);
      }
    },
    [fail],
  );

  // The connected endpoints behind the composer's pickers (Task 9.4
  // surface): fetched once; the picker's refresh action redials the probe.
  const loadEndpoints = useCallback(async (): Promise<void> => {
    try {
      setEndpoints(await api.listEndpoints());
    } catch (e) {
      fail(e);
    }
  }, [fail]);

  useEffect(() => {
    void loadEndpoints();
  }, [loadEndpoints]);

  // While any endpoint carries a probe_error (e.g. LiteLLM still starting after
  // a host reboot), poll quietly until the server's background probe recovery
  // clears it so the composer banner disappears without a manual reload.
  const hasEndpointProbeError = Boolean(
    endpoints?.some((ep) => Boolean(ep.probe_error)),
  );
  useEffect(() => {
    if (!hasEndpointProbeError) return;
    let cancel = false;
    const timer = window.setInterval(() => {
      void api
        .listEndpoints()
        .then((list) => {
          if (!cancel) setEndpoints(list);
        })
        .catch(() => {
          // Transient network errors during server bounce: keep existing state.
        });
    }, 10_000);
    return () => {
      cancel = true;
      window.clearInterval(timer);
    };
  }, [hasEndpointProbeError]);

  const harnessesLoadedRef = useRef(false);
  const harnessesPromiseRef = useRef<Promise<void> | null>(null);
  const loadHarnesses = useCallback(
    async (force = false): Promise<void> => {
      if (!force && harnessesLoadedRef.current) return;
      if (!force && harnessesPromiseRef.current) {
        return harnessesPromiseRef.current;
      }
      const pending = (async () => {
        try {
          const list = await api.listHarnesses();
          harnessesLoadedRef.current = true;
          setHarnesses(list);
        } catch (e) {
          fail(e);
        }
      })().finally(() => {
        if (harnessesPromiseRef.current === pending) {
          harnessesPromiseRef.current = null;
        }
      });
      harnessesPromiseRef.current = pending;
      return pending;
    },
    [fail],
  );

  useEffect(() => {
    if (signedOut) {
      harnessesLoadedRef.current = false;
      profileAuthFetchedRef.current = false;
      setProfileUser(null);
    }
  }, [signedOut]);

  const needsHarnesses =
    !signedOut &&
    loaded &&
    (selectedThread !== null ||
      isTiledMode ||
      railForm === "thread" ||
      mode === "chat" ||
      mode === "tomte" ||
      (mode === "projects" &&
        needsHarnessesForProjectsLanding(projects, endpoints)));
  useEffect(() => {
    if (needsHarnesses) {
      void loadHarnesses();
    }
  }, [needsHarnesses, loadHarnesses]);

  const refreshChats = useCallback(
    async (opts?: { quiet?: boolean }): Promise<void> => {
      const gen = ++chatsGenRef.current;
      try {
        const list = await modesApi.listChats();
        if (gen !== chatsGenRef.current) return;
        chatsLoadedRef.current = true;
        setChats(list);
        for (const c of list) {
          threadTitlesRef.current[c.id] = c.title;
        }
        liveStore.seedSessions(list);
        setSelectedChatId((cur) => {
          if (cur && list.some((c) => c.id === cur)) return cur;
          return list[0]?.id ?? null;
        });
      } catch (e) {
        if (e instanceof ApiError && e.code === "unauthorized") {
          fail(e);
        } else if (!opts?.quiet) {
          fail(e);
        }
      }
    },
    [fail],
  );

  useEffect(() => {
    if (paletteOpen && !chatsLoadedRef.current && !signedOut) {
      void refreshChats({ quiet: true });
    }
  }, [paletteOpen, signedOut, refreshChats]);

  const refreshProjectArtifacts = useCallback(
    async (projectId: string): Promise<void> => {
      try {
        const list = await modesApi.listProjectArtifacts(projectId);
        setProjectArtifacts((m) => ({ ...m, [projectId]: list }));
      } catch (e) {
        if (e instanceof ApiError && e.code === "unauthorized") {
          fail(e);
        }
      }
    },
    [fail],
  );
  const refreshProjectArtifactsRef = useRef(refreshProjectArtifacts);
  refreshProjectArtifactsRef.current = refreshProjectArtifacts;

  const refreshTomtes = useCallback(
    async (opts?: { quiet?: boolean }): Promise<void> => {
      const gen = ++tomtesGenRef.current;
      try {
        const list = await modesApi.listTomtes();
        if (gen !== tomtesGenRef.current) return;
        setTomtes(list);
        setTomtesLoaded(true);
        for (const t of list) {
          if (t.thread_id) {
            threadTitlesRef.current[t.thread_id] = `${t.name} (Tomte)`;
          }
        }
        // Sticky focus: keep the current selection whenever it is still in the
        // list (a background round must NEVER switch Tomtes); then the saved
        // wb.lastTomteId; only fall back to list[0] when neither exists.
        setSelectedTomteId((cur) => {
          const next = reconcileSelectedTomte({
            current: cur,
            list,
            lastSaved: loadLastTomteId(localStorage),
          });
          selectedTomteIdRef.current = next;
          return next;
        });
      } catch (e) {
        if (gen !== tomtesGenRef.current) return;
        if (e instanceof ApiError && e.code === "unauthorized") {
          fail(e);
        } else if (!opts?.quiet) {
          fail(e);
        }
      }
    },
    [fail],
  );
  const refreshTomtesRef = useRef(refreshTomtes);
  refreshTomtesRef.current = refreshTomtes;

  const refreshTomteDetail = useCallback(
    async (id: string): Promise<void> => {
      if (!id) return;
      const gen = ++tomteDetailGenRef.current;
      setTomteDetailLoading(true);
      try {
        const det = await modesApi.getTomte(id);
        if (
          gen !== tomteDetailGenRef.current ||
          selectedTomteIdRef.current !== id
        ) {
          return;
        }
        setTomteDetail(det);
      } catch (e) {
        if (
          gen !== tomteDetailGenRef.current ||
          selectedTomteIdRef.current !== id
        ) {
          return;
        }
        fail(e);
      } finally {
        if (gen === tomteDetailGenRef.current) {
          setTomteDetailLoading(false);
        }
      }
    },
    [fail],
  );
  const refreshTomteDetailRef = useRef(refreshTomteDetail);
  refreshTomteDetailRef.current = refreshTomteDetail;

  // Sticky focus: a background refresh must never fight an explicit in-app
  // navigation that has not reached the server yet. onOpenEscalated /
  // onOpenPromoted pin the (project, thread) they just selected here; the
  // refreshAll below re-validates that pin against the fresh thread lists and
  // keeps it when the thread exists (and is a plain project thread).
  const pinnedThreadSelectionRef = useRef<{
    projectId: string;
    threadId: string | null;
  } | null>(null);

  const refreshAll = useCallback(async (): Promise<void> => {
    try {
      const ps = await api.listProjects();
      setProjects(ps);
      const gens = new Map<string, number>();
      for (const p of ps) {
        const g = (threadsGenRef.current[p.id] ?? 0) + 1;
        threadsGenRef.current[p.id] = g;
        gens.set(p.id, g);
      }
      const results = await Promise.allSettled(
        ps.map((p) =>
          api.listThreads(p.id).then(
            (list) => ({ pid: p.id, list }),
            (reason) => Promise.reject({ pid: p.id, reason }),
          ),
        ),
      );
      const nextThreads: Record<string, Thread[]> = {};
      const failedProjectIds = new Set<string>();
      const allSeed: Thread[] = [];
      let firstErr: unknown = null;
      for (const r of results) {
        if (r.status === "fulfilled") {
          const { pid, list } = r.value;
          if ((threadsGenRef.current[pid] ?? 0) !== gens.get(pid)) {
            continue;
          }
          nextThreads[pid] = list;
          for (const t of list) {
            threadTitlesRef.current[t.id] = threadDisplayTitle(t);
            allSeed.push(t);
          }
        } else {
          const rejected = r.reason as { pid?: string; reason?: unknown };
          if (typeof rejected?.pid === "string") {
            failedProjectIds.add(rejected.pid);
          }
          if (firstErr === null) {
            firstErr = rejected?.reason ?? r.reason;
          }
        }
      }
      if (Object.keys(nextThreads).length > 0) {
        threadsRef.current = { ...threadsRef.current, ...nextThreads };
        setThreads((m) => ({ ...m, ...nextThreads }));
        liveStore.seedSessions(allSeed);
      }
      // Sticky focus: preserve already-known local threads for any project
      // whose listThreads() call failed so a partial refresh failure never
      // drops a freshly created/pinned thread or resets selection.
      const pinned = pinnedThreadSelectionRef.current;
      pinnedThreadSelectionRef.current = null;
      const resolved = resolveRefreshedSelection({
        projects: ps,
        previousThreads: threadsRef.current,
        fetchedThreads: nextThreads,
        failedProjectIds,
        pinned,
        persistedProjectId: loadLastProjectId(localStorage),
        persistedThreadId: loadLastThreadId(localStorage),
        restoreFn: restoreProjectThread,
      });
      setSelectedProject(resolved.selectedProject);
      setSelectedThread(resolved.selectedThread);
      setSignedOut(false);
      if (firstErr !== null) {
        fail(firstErr);
        refreshBannerRef.current = true;
      } else {
        setBanner(null);
      }
      // Only a fully clean sweep may vouch for the thread lists' truth; the
      // tile pruner trusts this flag, not merely `loaded`.
      setThreadsCleanLoaded(firstErr === null);
      setLoaded(true);
    } catch (e) {
      fail(e);
    }
  }, [fail]);

  useEffect(() => {
    void refreshAll();
    void refreshTomtes({ quiet: true });
  }, [refreshAll, refreshTomtes]);

  // Only run the 15s refreshTomtes fallback poller when in Tomtes mode or
  // when no /events WebSocket is connected; on Projects/Chat with WS live,
  // rely on WS events (tomte.*) instead of polling /api/v1/tomtes.
  useEffect(() => {
    if (!shouldPollTomtes(signedOut, mode, wsConnected)) return;
    const onFocus = (): void => {
      void refreshTomtes({ quiet: true });
    };
    window.addEventListener("focus", onFocus);
    const timer = window.setInterval(() => {
      void refreshTomtes({ quiet: true });
    }, 15_000);
    return () => {
      window.removeEventListener("focus", onFocus);
      window.clearInterval(timer);
    };
  }, [signedOut, mode, wsConnected, refreshTomtes]);

  useEffect(() => {
    if (mode === "chat") {
      void refreshChats({ quiet: true });
    } else if (mode === "design") {
      if (selectedProject) void refreshProjectArtifacts(selectedProject);
      if (selectedThread) void refreshPreview(selectedThread);
    } else if (mode === "tomte") {
      void refreshTomtes({ quiet: true });
    }
  }, [
    mode,
    selectedProject,
    selectedThread,
    refreshChats,
    refreshProjectArtifacts,
    refreshPreview,
    refreshTomtes,
  ]);

  // --- WS streams: one socket per thread shown (contract) -------------------

  // Monotonic generation per thread: a stale /held response (an earlier
  // trigger still in flight) must not overwrite a newer one — the queue only
  // moves forward, and a lagging "pending" would flash a recorded card back
  // to pending (which the house law and the DOM pass both forbid).
  const heldGen = useRef<Record<string, number>>({});

  const refreshHeld = useCallback(
    async (tid: string, signal?: AbortSignal): Promise<void> => {
      heldGen.current[tid] = (heldGen.current[tid] ?? 0) + 1;
      const gen = heldGen.current[tid];
      try {
        const body = await api.listHeld(tid, signal ? { signal } : undefined);
        if (heldGen.current[tid] !== gen) {
          return; // a newer refresh owns the state now
        }
        liveStore.setHeldDecisions(tid, body.decisions);
      } catch (e) {
        if (!isAbortError(e)) fail(e);
      }
    },
    [fail],
  );

  const deltaBufRef = useRef<Map<string, { text: string; thought: string }>>(
    new Map(),
  );
  const deltaRafRef = useRef<number | null>(null);

  const flushDeltas = useCallback((): void => {
    if (deltaRafRef.current !== null) {
      window.cancelAnimationFrame(deltaRafRef.current);
      deltaRafRef.current = null;
    }
    const buf = deltaBufRef.current;
    if (buf.size === 0) return;
    const entries = Array.from(buf.entries());
    buf.clear();
    liveStore.appendDeltas(entries);
  }, []);

  useEffect(() => {
    return () => {
      if (deltaRafRef.current !== null) {
        window.cancelAnimationFrame(deltaRafRef.current);
        deltaRafRef.current = null;
      }
      deltaBufRef.current.clear();
    };
  }, []);

  const applyFrame = useCallback(
    (tid: string, env: WsEnvelope): void => {
      // Historical replay of an already-idle thread (idle snapshot with
      // session: null, then ring frames from finished sessions): drop the
      // frame before any state change so no phantom "running" status,
      // "the session finished" notification, or hasActive pulse is emitted.
      if (liveStore.isStaleIdleReplay(tid, env)) {
        return;
      }
      const activeSessionBefore = liveStore.getSession(tid);
      if (env.kind === "text_delta" || env.kind === "thought_delta") {
        if (
          activeSessionBefore !== null &&
          env.session_id &&
          env.session_id !== activeSessionBefore.id &&
          isOlderSessionFrame(activeSessionBefore, env.session_id, env.ts)
        ) {
          return;
        }
        const delta = (env.payload as { delta: string }).delta;
        if (delta !== "") {
          const cur = deltaBufRef.current.get(tid) ?? { text: "", thought: "" };
          if (env.kind === "text_delta") {
            cur.text += delta;
          } else {
            cur.thought += delta;
          }
          deltaBufRef.current.set(tid, cur);
          if (deltaRafRef.current === null) {
            deltaRafRef.current = window.requestAnimationFrame(flushDeltas);
          }
        }
        return;
      }
      if (deltaBufRef.current.size > 0) {
        flushDeltas();
      }
      const staleSessionStart =
        env.kind === "session_started" &&
        isOlderSessionFrame(
          activeSessionBefore,
          (env.payload as { session_id: string }).session_id,
          (env.payload as { started_at?: string }).started_at || env.ts,
        );
      const staleSessionStop =
        env.kind === "session_stopped" &&
        activeSessionBefore !== null &&
        activeSessionBefore.id !==
          (env.payload as PayloadSessionStopped).session_id;
      const staleOlderFrame =
        staleSessionStart ||
        staleSessionStop ||
        (env.kind !== "snapshot" &&
          env.kind !== "session_started" &&
          env.kind !== "session_stopped" &&
          activeSessionBefore !== null &&
          Boolean(env.session_id) &&
          env.session_id !== activeSessionBefore.id &&
          isOlderSessionFrame(activeSessionBefore, env.session_id!, env.ts));

      liveStore.applyFrame(tid, env);
      if (staleOlderFrame) {
        return;
      }
      // Reconcile cached thread/chat session summaries whenever a WS snapshot
      // arrives (initial connect or reconnect). If a session finished while
      // the socket was disconnected and the session_stopped frame was missed,
      // clearing t.session here prevents `live[id]?.session ?? t.session` from
      // pinning a stale "working" badge until Ctrl+R, and hydrates the final
      // durable transcript immediately.
      if (env.kind === "snapshot") {
        const snap = env.payload as PayloadSnapshot | null;
        const rawSession = snap?.session ?? null;
        const snapSession =
          rawSession && isSessionWorking(rawSession)
            ? {
                id: rawSession.id,
                status: rawSession.status,
                model: rawSession.model,
                started_at: rawSession.started_at,
              }
            : null;
        let hadStaleSession = false;
        let snapProjectId: string | null = null;
        for (const [pid, list] of Object.entries(threadsRef.current)) {
          const match = list.find((t) => t.id === tid);
          if (match) {
            snapProjectId = pid;
            if (match.session !== null && snapSession === null) {
              hadStaleSession = true;
            }
            break;
          }
        }
        setThreads((prev) => {
          let changed = false;
          const next: Record<string, Thread[]> = {};
          for (const [pid, list] of Object.entries(prev)) {
            let listChanged = false;
            const mapped = list.map((t) => {
              if (t.id !== tid) return t;
              const same =
                (t.session === null && snapSession === null) ||
                (t.session !== null &&
                  snapSession !== null &&
                  t.session.id === snapSession.id &&
                  t.session.status === snapSession.status &&
                  t.session.model === snapSession.model);
              if (same) return t;
              listChanged = true;
              return { ...t, session: snapSession };
            });
            if (listChanged) {
              changed = true;
              next[pid] = mapped;
            } else {
              next[pid] = list;
            }
          }
          return changed ? next : prev;
        });
        setChats((prev) => {
          let changed = false;
          const next = prev.map((c) => {
            if (c.id !== tid) return c;
            const same =
              (c.session === null && snapSession === null) ||
              (c.session !== null &&
                snapSession !== null &&
                c.session.id === snapSession.id &&
                c.session.status === snapSession.status &&
                c.session.model === snapSession.model);
            if (same) return c;
            changed = true;
            return { ...c, session: snapSession };
          });
          return changed ? next : prev;
        });
        if (hadStaleSession) {
          void refreshMessages(tid);
          if (snapProjectId) {
            void refreshThreads(snapProjectId);
          }
        }
      }
      if (env.kind === "held_step") {
        const p = env.payload as PayloadHeldStep;
        notifyDesktop({
          kind: "held_step",
          threadId: tid,
          detail: `${p.tool} is held — your decision is needed`,
        });
      } else if (env.kind === "session_stopped") {
        const p = env.payload as PayloadSessionStopped;
        if (p.reason === "finished" || p.reason === "error") {
          notifyDesktop({
            kind: p.reason === "finished" ? "done" : "error",
            threadId: tid,
            detail:
              p.reason === "finished"
                ? "the session finished"
                : "the session errored",
          });
        }
      }
      if (HELD_TRIGGERS.has(env.kind)) {
        if (env.kind === "snapshot") {
          const s =
            (env.payload as { session?: unknown } | null)?.session ?? null;
          if (
            tid === selectedThreadRef.current ||
            s !== null ||
            liveStore.isHeld(tid)
          ) {
            void refreshHeld(tid);
          }
        } else if (env.kind === "tool_end") {
          const callId = (env.payload as { call_id?: string } | null)?.call_id;
          const linkedDecision =
            callId !== undefined &&
            liveStore
              .getTranscript(tid)
              .tools.some(
                (t) => t.call_id === callId && Boolean(t.decision_id),
              );
          if (liveStore.isHeld(tid) || linkedDecision) {
            void refreshHeld(tid);
          }
        } else {
          void refreshHeld(tid);
        }
      }
      if (env.kind === "preview.updated") {
        const st = (env.payload as { status?: PreviewStatusResponse }).status;
        if (st && Array.isArray(st.tabs)) {
          setPreviewByThread((m) => ({ ...m, [tid]: st }));
        } else {
          void refreshPreview(tid);
        }
      }
      const isVisibleQueueThread =
        tid === selectedThreadRef.current ||
        autotileTileIdsRef.current.has(tid) ||
        tid === selectedChatIdRef.current;
      if (env.kind === "queue.updated") {
        const items = (env.payload as { items?: QueuedMessage[] }).items;
        if (Array.isArray(items)) {
          setQueued((m) => ({ ...m, [tid]: items }));
        } else if (isVisibleQueueThread) {
          void refreshQueue(tid);
        }
      }
      if (env.kind === "turn.steered") {
        if (isVisibleQueueThread) {
          void refreshQueue(tid);
        }
        void refreshMessages(tid);
      }
      if (env.kind === "session_started" || env.kind === "session_stopped") {
        if (isVisibleQueueThread && (queuedRef.current[tid]?.length ?? 0) > 0) {
          void refreshQueue(tid);
        }
      }
      if (
        env.kind === "thread.forked" ||
        env.kind === "thread.merged_back" ||
        env.kind === "thread.launched" ||
        env.kind === "subagent.updated"
      ) {
        const pid = selectedProjectRef.current;
        if (pid) void refreshThreads(pid);
        const launchedPid = (env.payload as { project_id?: string } | undefined)
          ?.project_id;
        if (launchedPid && launchedPid !== pid) {
          void refreshThreads(launchedPid);
        }
      }
      if (env.kind === "session_started") {
        const p = env.payload as {
          session_id: string;
          model: string;
          started_at?: string;
        };
        const startedAt = p.started_at || env.ts || new Date().toISOString();
        setChats((prev) => {
          if (!prev.some((c) => c.id === tid)) return prev;
          return prev.map((c) =>
            c.id === tid
              ? {
                  ...c,
                  session: {
                    id: p.session_id,
                    status: "running",
                    model: p.model,
                    started_at: startedAt,
                  },
                }
              : c,
          );
        });
        setDismissedFailedSubagents((prev) => {
          if (!prev.has(tid)) return prev;
          const next = new Set(prev);
          next.delete(tid);
          return next;
        });
        setThreads((prev) => {
          let changed = false;
          const next: Record<string, Thread[]> = {};
          for (const [pid, list] of Object.entries(prev)) {
            let listChanged = false;
            const mapped = list.map((t) => {
              if (t.id === tid) {
                listChanged = true;
                const isSub = Boolean(
                  t.is_subagent ||
                  t.parent_thread_id ||
                  t.launched_by_thread_id,
                );
                return {
                  ...t,
                  session: {
                    id: p.session_id,
                    status: "running",
                    model: p.model,
                    started_at: startedAt,
                  },
                  ...(isSub ? { subagent_status: "running" as const } : {}),
                  last_session_status: "running",
                  last_session_model: p.model || t.last_session_model,
                };
              }
              return t;
            });
            if (listChanged) {
              changed = true;
              next[pid] = mapped;
            } else {
              next[pid] = list;
            }
          }
          return changed ? next : prev;
        });
        void refreshMessages(tid);
      }
      if (env.kind === "artifact.rendered" || env.kind === "artifact.deleted") {
        void refreshArtifacts(tid);
        if (selectedProjectRef.current) {
          void refreshProjectArtifactsRef.current(selectedProjectRef.current);
        }
      }
      if (
        env.kind === "secret.requested" ||
        env.kind === "secret.resolved" ||
        env.kind === "secret.ref_consumed" ||
        env.kind === "secret.ref_revoked"
      ) {
        void refreshSecretRequests(tid);
        if (env.kind === "secret.requested") {
          const p = env.payload as { label?: string };
          notifyDesktop({
            kind: "held_step",
            threadId: tid,
            detail: p.label
              ? `Secret needed: ${p.label}`
              : "A secret input is needed",
          });
        }
      }
      if (
        env.kind === "pr.linked" ||
        env.kind === "pr.unlinked" ||
        env.kind === "pr.watch_state" ||
        env.kind === "pr.wake"
      ) {
        void refreshThreadPulls(tid);
      }
      if (env.kind === "question.asked" || env.kind === "question.resolved") {
        void refreshQuestions(tid);
        const pid = selectedProjectRef.current;
        if (pid) {
          void refreshThreads(pid);
        }
        for (const [tpid, list] of Object.entries(threadsRef.current)) {
          if (tpid !== pid && list.some((t) => t.id === tid)) {
            void refreshThreads(tpid);
            break;
          }
        }
        if (env.kind === "question.asked") {
          const p = env.payload as { questions?: { question?: string }[] };
          const firstQ = p.questions?.[0]?.question;
          notifyDesktop({
            kind: "held_step",
            threadId: tid,
            detail: firstQ
              ? `Question: ${firstQ}`
              : "An agent is waiting for your answer",
          });
        }
      }
      if (env.kind === "thread.inter_message") {
        void refreshThreadSends(tid);
        void refreshQueue(tid);
        void refreshMessages(tid);
      }
      if (shouldRefreshLeasesOnFrame(env.kind)) {
        if (env.kind === "snapshot") {
          const s =
            (env.payload as { session?: unknown } | null)?.session ?? null;
          if (
            tid === selectedThreadRef.current ||
            autotileTileIdsRef.current.has(tid) ||
            s !== null
          ) {
            void refreshLeases(tid);
          }
        } else {
          void refreshLeases(tid);
        }
      }
      if (env.kind === "thread.workspace_changed") {
        const pid = selectedProjectRef.current;
        if (pid) {
          void refreshThreads(pid);
        }
        for (const [tpid, list] of Object.entries(threadsRef.current)) {
          if (tpid !== pid && list.some((t) => t.id === tid)) {
            void refreshThreads(tpid);
            break;
          }
        }
        void refreshMessages(tid);
      }
      if (env.kind.startsWith("loop.")) {
        setLoopTickByThread((m) => ({ ...m, [tid]: (m[tid] ?? 0) + 1 }));
      }
      if (
        env.kind.startsWith("tomte.") ||
        (env.kind === "tool_end" &&
          isTomteMutatingTool((env.payload as { tool?: unknown } | null)?.tool))
      ) {
        void refreshTomtesRef.current({ quiet: true });
        if (selectedTomteIdRef.current) {
          void refreshTomteDetailRef.current(selectedTomteIdRef.current);
        }
      }
      const matchedTomte = tomtesRef.current.find((t) => t.thread_id === tid);
      if (
        matchedTomte &&
        (env.kind === "held_step" ||
          env.kind === "held_resolved" ||
          env.kind === "question.asked" ||
          env.kind === "question.resolved" ||
          env.kind === "secret.requested" ||
          env.kind === "secret.resolved" ||
          env.kind === "secret.ref_consumed" ||
          env.kind === "secret.ref_revoked" ||
          env.kind === "session_started" ||
          env.kind === "session_stopped" ||
          env.kind.startsWith("loop."))
      ) {
        void refreshTomtesRef.current({ quiet: true });
        if (matchedTomte.id === selectedTomteIdRef.current) {
          void refreshTomteDetailRef.current(matchedTomte.id);
        }
      }
      if (
        env.kind === "task_spawned" ||
        env.kind === "task_state" ||
        env.kind === "task_finished" ||
        env.kind === "task_applied"
      ) {
        void refreshChildTasks(tid);
        if (env.kind === "task_applied") {
          setGitTickByThread((m) => ({ ...m, [tid]: (m[tid] ?? 0) + 1 }));
        }
        const pid = selectedProjectRef.current;
        if (pid) {
          void refreshThreads(pid);
        }
        for (const [tpid, list] of Object.entries(threadsRef.current)) {
          if (tpid !== pid && list.some((t) => t.id === tid)) {
            void refreshThreads(tpid);
            break;
          }
        }
      }
      if (
        env.kind === "schedule.created" ||
        env.kind === "schedule.updated" ||
        env.kind === "schedule.deleted" ||
        env.kind === "schedule.run"
      ) {
        const p = env.payload as { project_id?: string };
        const pid = p.project_id || selectedProjectRef.current;
        if (pid) {
          void refreshScheduledTasks(pid);
        }
      }
      // Terminal (Task 9.5): once the finished turn is in the durable
      // transcript, retire the live card — the turn then renders from the
      // same source a reload renders from. A failed hydration keeps the live
      // card up (loud, visible) rather than dropping the turn's text.
      // A follow-up that already started keeps its live tail.
      if (env.kind === "session_stopped") {
        const stoppedPayload = env.payload as PayloadSessionStopped;
        const stoppedId = stoppedPayload.session_id;
        // A server shutdown/restart interruption is cancelled, not failed: the
        // work did not break, so it must not pin a red pill.
        const isFailedStop = stoppedPayload.reason === "error";
        const nextSubStatus: SubagentStatus = isFailedStop
          ? "failed"
          : stoppedPayload.reason === "stopped_by_operator" ||
              stoppedPayload.reason === "stopped_by_server_shutdown"
            ? "cancelled"
            : "done";
        const nextLastStatus =
          isFailedStop || stoppedPayload.reason === "stopped_by_server_shutdown"
            ? "error"
            : "finished";
        let stoppedProjectId: string | null = null;
        for (const [pid, list] of Object.entries(threadsRef.current)) {
          if (list.some((t) => t.id === tid)) {
            stoppedProjectId = pid;
            break;
          }
        }
        setChats((prev) => {
          if (!prev.some((c) => c.id === tid && c.session?.id === stoppedId))
            return prev;
          return prev.map((c) =>
            c.id === tid && c.session?.id === stoppedId
              ? { ...c, session: null }
              : c,
          );
        });
        // Clear the cached thread-list session summary immediately so live indicators
        // and finished sub-agent rows auto-hide without waiting for reload. Guard
        // against stale stopped events overwriting a newer follow-up turn.
        setThreads((prev) => {
          let changed = false;
          const next: Record<string, Thread[]> = {};
          for (const [pid, list] of Object.entries(prev)) {
            let listChanged = false;
            const mapped = list.map((t) => {
              if (t.id === tid) {
                const isSub = Boolean(
                  t.is_subagent ||
                  t.parent_thread_id ||
                  t.launched_by_thread_id,
                );
                const sessionMatches =
                  t.session !== null && t.session.id === stoppedId;
                const noNewerSession = t.session === null || sessionMatches;
                if (sessionMatches || (isSub && noNewerSession)) {
                  listChanged = true;
                  return {
                    ...t,
                    session: sessionMatches ? null : t.session,
                    ...(isSub ? { subagent_status: nextSubStatus } : {}),
                    last_session_status: nextLastStatus,
                    ...(isSub && isFailedStop
                      ? { last_session_finished_at: new Date().toISOString() }
                      : {}),
                  };
                }
              }
              return t;
            });
            if (listChanged) {
              changed = true;
              next[pid] = mapped;
            } else {
              next[pid] = list;
            }
          }
          return changed ? next : prev;
        });
        if (stoppedProjectId) {
          void refreshThreads(stoppedProjectId);
        }
        void refreshMessages(tid).then((ok) => {
          if (!ok) {
            return;
          }
          liveStore.retireSession(tid, stoppedId);
        });
      }
    },
    [
      flushDeltas,
      refreshArtifacts,
      refreshChildTasks,
      refreshHeld,
      refreshMessages,
      refreshQuestions,
      refreshScheduledTasks,
      refreshSecretRequests,
      refreshThreadPulls,
      refreshQueue,
      refreshPreview,
      refreshThreadSends,
      refreshThreads,
    ],
  );

  const threadIdsKey = useMemo(
    () =>
      computeActiveThreadStreamIds({
        mode,
        isTiledMode,
        selectedThread,
        selectedChatId,
        selectedTomteId,
        autotileTileIds: autotile.tileIds,
        tomteStageIds: tomteStage.stageIds,
        threadsByProject: threads,
        chats,
        tomtes,
        isLiveThread: (t) => isThreadLive(live, t as Thread),
        isLiveSession: (s) => isSessionWorking(s as Thread["session"]),
        isActiveSubagent: (status) => isActiveSubagentStatus(status as SubagentStatus),
      }).join(","),
    [
      mode,
      isTiledMode,
      threads,
      chats,
      live,
      selectedThread,
      selectedChatId,
      selectedTomteId,
      tomtes,
      autotile.tileIds,
      tomteStage.stageIds,
    ],
  );
  useEffect(() => {
    const wanted = threadIdsKey ? threadIdsKey.split(",") : [];
    const open = streamsRef.current;
    const connected = connectedStreamsRef.current;
    let countChanged = false;
    for (const [id, stream] of open) {
      if (!wanted.includes(id)) {
        stream.close();
        open.delete(id);
        if (connected.delete(id)) countChanged = true;
      }
    }
    if (countChanged) {
      setWsConnectedCount(connected.size);
    }
    for (const id of wanted) {
      if (open.has(id)) {
        continue;
      }
      open.set(
        id,
        openThreadEvents(id, {
          onFrame: (env) => applyFrame(id, env),
          onStatusChange: (isOpen) => {
            const changed = isOpen
              ? !connected.has(id) && (connected.add(id), true)
              : connected.delete(id);
            if (changed) {
              setWsConnectedCount(connected.size);
            }
          },
          // O16: the marker fires only when the reconnect's snapshot
          // reports a real hole (replay_truncated) — bounded and explicit
          // instead of always-on. The durable transcript is re-hydrated so
          // completed turns are whole again; the live card keeps the
          // flag because a gap inside the RUNNING turn is real.
          onReplayTruncated: () => {
            void refreshMessages(id);
            void refreshHeld(id);
            void refreshLeases(id);
            void refreshArtifacts(id);
            void refreshSecretRequests(id);
            void refreshQuestions(id);
            void refreshThreadSends(id);
            if (
              id === selectedThreadRef.current ||
              autotileTileIdsRef.current.has(id) ||
              id === selectedChatIdRef.current
            ) {
              void refreshQueue(id);
            }
            void refreshPreview(id);
            void refreshThreadPulls(id);
            void refreshChildTasks(id);
            liveStore.markReconnected(id);
          },
          onClosed: () => {
            open.delete(id);
            if (connected.delete(id)) {
              setWsConnectedCount(connected.size);
            }
          },
        }),
      );
    }
  }, [
    threadIdsKey,
    applyFrame,
    refreshMessages,
    refreshHeld,
    refreshArtifacts,
    refreshSecretRequests,
    refreshQuestions,
    refreshQueue,
    refreshPreview,
    refreshThreadSends,
    refreshThreadPulls,
    refreshChildTasks,
  ]);

  useEffect(() => {
    const open = streamsRef.current;
    const connected = connectedStreamsRef.current;
    return () => {
      for (const stream of open.values()) {
        stream.close();
      }
      open.clear();
      connected.clear();
    };
  }, []);

  // Selecting a thread hydrates its durable transcript and the held queue
  // (Task 9.5: a reload is not the 512-frame ring; a thread parked with a
  // pending decision on a restarted server shows its card immediately).
  // A single AbortController cancels stale in-flight fetches when switching
  // rapidly between threads.
  useEffect(() => {
    const tid = selectedThread;
    if (tid === null) {
      return;
    }
    const ac = new AbortController();
    const { signal } = ac;
    void refreshMessages(tid, signal);
    void refreshHeld(tid, signal);
    void refreshLeases(tid, signal);
    void refreshArtifacts(tid, signal);
    void refreshSecretRequests(tid, signal);
    void refreshQuestions(tid, signal);
    void refreshThreadSends(tid, signal);
    void refreshThreadPulls(tid, signal);
    void refreshChildTasks(tid, signal);
    const selObj = Object.values(threadsRef.current)
      .flat()
      .find((t) => t.id === tid);
    if ((selObj?.queued_message_count ?? 0) > 0) {
      void refreshQueue(tid, signal);
    }
    return () => {
      ac.abort();
    };
  }, [
    selectedThread,
    refreshMessages,
    refreshHeld,
    refreshLeases,
    refreshArtifacts,
    refreshSecretRequests,
    refreshQuestions,
    refreshQueue,
    refreshThreadSends,
    refreshThreadPulls,
    refreshChildTasks,
  ]);

  // --- Multi-Stream Autotile: cockpit effects -------------------------------
  // Prune tiles whose threads were deleted or archived — but only once the
  // thread lists have CLEANLY loaded: a transient fetch error for one project
  // must never wipe persisted cross-project tiles from localStorage.
  useEffect(() => {
    if (!loaded || !threadsCleanLoaded) return;
    if (Object.keys(threads).length === 0) return;
    const valid = new Set<string>();
    for (const [pid, list] of Object.entries(threads)) {
      const proj = (projects ?? EMPTY_PROJECTS).find((p) => p.id === pid);
      if (proj?.archived_at) continue;
      for (const t of list) {
        if (!t.archived_at) valid.add(t.id);
      }
    }
    setAutotile((prev) => {
      const next = pruneMissingTiles(prev, valid);
      return next === prev ? prev : next;
    });
  }, [loaded, threadsCleanLoaded, threads, projects]);

  // While tiled, selectedThread tracks the focused tile so the Activity
  // sidebar, header info, and any single-stream surfaces all target it.
  useEffect(() => {
    if (!isTiledMode) return;
    const fid = autotile.focusedId;
    if (fid === null) return;
    if (fid === selectedThread) return;
    for (const [pid, list] of Object.entries(threads)) {
      if (list.some((t) => t.id === fid)) {
        if (pid !== selectedProject) setSelectedProject(pid);
        setSelectedThread(fid);
        return;
      }
    }
  }, [
    isTiledMode,
    autotile.focusedId,
    selectedThread,
    selectedProject,
    threads,
  ]);

  // Hydrate every tiled thread's durable state (transcript, held queue,
  // questions, secrets) the moment it joins the grid — not only the focused
  // one. The WS streams for all tiles are opened by the threadIdsKey effect.
  const tiledHydrationKey = isTiledMode ? autotile.tileIds.join(",") : "";
  useEffect(() => {
    if (tiledHydrationKey === "") return;
    const ac = new AbortController();
    const { signal } = ac;
    const loadedList = Object.values(threadsRef.current).flat();
    for (const tid of tiledHydrationKey.split(",")) {
      void refreshMessages(tid, signal);
      void refreshHeld(tid, signal);
      void refreshLeases(tid, signal);
      void refreshSecretRequests(tid, signal);
      void refreshQuestions(tid, signal);
      const thObj = loadedList.find((t) => t.id === tid);
      if (
        (thObj?.queued_message_count ?? 0) > 0 ||
        (queuedRef.current[tid]?.length ?? 0) > 0
      ) {
        void refreshQueue(tid, signal);
      }
    }
    return () => {
      ac.abort();
    };
  }, [
    tiledHydrationKey,
    refreshMessages,
    refreshHeld,
    refreshLeases,
    refreshSecretRequests,
    refreshQuestions,
    refreshQueue,
  ]);

  // Track per-tile signals with monotonic sequences: an alert (pending held
  // record, pending question, pending secret, or a failed session) or a turn
  // finishing bumps its thread's counter. Both edges are evaluated
  // independently (recordTileEdges): a turn that ends straight into a failure
  // or a held record records finishedSeq AND alertSeq, never just one. The
  // tracker is pruned to the current tiles so a removed-then-re-added thread
  // with a pending alert still fires a clean rising edge.
  useEffect(() => {
    if (!isTiledMode) return;
    let changed = false;
    const nextRecs = { ...autotileRecs };
    const nextPrev: Record<string, { hasAlert: boolean; running: boolean }> = {};
    const tiled = new Set(autotile.tileIds);
    for (const key of Object.keys(prevAutotileLiveRef.current)) {
      if (!tiled.has(key)) {
        delete nextRecs[key];
        changed = true;
      }
    }
    for (const tid of autotile.tileIds) {
      const st = live[tid] ?? liveStore.getThreadStatus(tid);
      const running = st?.session !== null && st?.session !== undefined;
      const hasAlert =
        st?.held === true ||
        (userQuestions[tid] ?? EMPTY_QUESTIONS).some(
          (q) => q.status === "pending",
        ) ||
        (secretReqs[tid] ?? EMPTY_SECRETS).some((r) => r.status === "pending") ||
        (st?.heldRecords ?? EMPTY_DECISIONS).some((d) => d.status === "pending") ||
        st?.session?.status === "failed";
      if (
        prevAutotileLiveRef.current[tid] === undefined ||
        nextRecs[tid] === undefined
      ) {
        changed = true;
      }
      if (running) autotileSeqCounterRef.current += 1;
      const { prevEntry, recOut } = recordTileEdges(
        prevAutotileLiveRef.current,
        tid,
        { hasAlert, running },
        autotileSeqCounterRef.current,
        nextRecs[tid],
      );
      nextRecs[tid] = recOut;
      nextPrev[tid] = prevEntry;
    }
    if (changed) {
      setAutotileRecs(nextRecs);
    }
    prevAutotileLiveRef.current = nextPrev;
  }, [
    isTiledMode,
    autotile.tileIds,
    live,
    userQuestions,
    secretReqs,
    autotileRecs,
  ]);

  // Safe smart auto-focus: alerts beat finished turns, but a non-empty draft
  // or recent typing in the focused pane always wins (focus never steals
  // input). Handled watermarks stop the same signal from firing twice.
  useEffect(() => {
    if (!isTiledMode || !autotile.autoFocus) return;
    const focusedId = autotile.focusedId;
    if (focusedId === null) return;
    const signals = buildAutotileSignals(autotile.tileIds, autotileRecs);
    const pick = pickAutoFocusTarget(autotile, signals, {
      composerHasText: loadDraft(`project:${focusedId}`).trim().length > 0,
      isUserTyping:
        Date.now() - (lastTypedAtRef.current[focusedId] ?? 0) <
        AUTOTILE_TYPING_FRESH_MS,
      lastHandledAlertSeq: handledSeqsRef.current.alertSeq,
      lastHandledFinishedSeq: handledSeqsRef.current.finishedSeq,
    });
    if (pick === null) return;
    handledSeqsRef.current = {
      alertSeq: Math.max(handledSeqsRef.current.alertSeq, pick.seq),
      finishedSeq: Math.max(handledSeqsRef.current.finishedSeq, pick.seq),
    };
    setAutotile((prev) =>
      prev.focusedId === pick.threadId ? prev : focusTile(prev, pick.threadId),
    );
  }, [isTiledMode, autotile, autotileRecs]);

  // Typing detector for the focused composer: a keydown in the shared tiled
  // composer's textarea marks the focused tile as "being typed in" so the
  // auto-focus picker stays out of the way, and bumps draftRev so the
  // focused pane's "draft saved" chip tracks the fresh keystrokes live.
  useEffect(() => {
    if (!isTiledMode) return;
    const onKey = (ev: KeyboardEvent): void => {
      const el = ev.target;
      if (!(el instanceof HTMLElement)) return;
      const composerInput = el.closest?.("[data-composer-input]");
      if (composerInput === null) return;
      const focused = autotileFocusedIdRef.current;
      if (focused !== null) {
        lastTypedAtRef.current[focused] = Date.now();
      }
      setDraftRev((r) => r + 1);
    };
    document.addEventListener("keydown", onKey, true);
    return () => document.removeEventListener("keydown", onKey, true);
  }, [isTiledMode]);

  useEffect(() => {
    if (selectedProject === null) return;
    void refreshScheduledTasks(selectedProject);
  }, [selectedProject, refreshScheduledTasks]);

  useEffect(() => {
    if (selectedChatId === null) return;
    void refreshMessages(selectedChatId);
    void refreshArtifacts(selectedChatId);
  }, [selectedChatId, refreshMessages, refreshArtifacts]);

  const activeTomteRecord = useMemo(
    () => tomtes.find((t) => t.id === selectedTomteId) ?? null,
    [tomtes, selectedTomteId],
  );
  const activeTomteThreadId = activeTomteRecord?.thread_id || null;

  // --- Tomte Stage (1–8): actions & effects (Projects autotileState parity) --
  const [tomteStageFlashId, setTomteStageFlashId] = useState<string | null>(null);
  const flashTomteStage = useCallback((id: string | null): void => {
    if (id === null) return;
    setTomteStageFlashId(id);
    window.setTimeout(
      () => setTomteStageFlashId((cur) => (cur === id ? null : cur)),
      1200,
    );
  }, []);
  const stageIndexById = useMemo(() => {
    const map: Record<string, number> = {};
    tomteStage.stageIds.forEach((id, i) => {
      map[id] = i + 1;
    });
    return map;
  }, [tomteStage.stageIds]);
  const stageFull = tomteStage.stageIds.length >= MAX_TOMTE_STAGE;

  // Tile a Tomte from the rail (the "+" button, or a drop from the rail card):
  // a fresh tile when there is room, otherwise a focus of the existing tile.
  // When full (8/8), flash the focused tile and do NOT desync selectedTomteId.
  const addToStage = useCallback(
    (id: string): void => {
      const cur = tomteStageRef.current;
      const res = addTomteToStage(cur, id);
      if (res.status === "full") {
        flashTomteStage(cur.focusedId ?? cur.stageIds[0] ?? null);
        return;
      }
      tomteStageRef.current = res.state;
      setTomteStage(res.state);
      flashTomteStage(res.flashId);
      setSelectedTomteId(id);
    },
    [flashTomteStage],
  );
  const removeFromStage = useCallback(
    (id: string): void => {
      const prev = tomteStageRef.current;
      const next = removeTomteFromStage(prev, id);
      tomteStageRef.current = next;
      setTomteStage(next);
      // 2 → 1 collapses the stage to empty (Projects removeTile parity): one
      // tile is single-stream, so hand the selection to the surviving Tomte
      // instead of stranding a stuck 1-tile grid with no hero behind it.
      if (prev.stageIds.length >= 2 && next.stageIds.length === 0) {
        const survivor = prev.stageIds.find((t) => t !== id) ?? null;
        if (survivor !== null) {
          setSelectedTomteId(survivor);
          void refreshTomteDetail(survivor);
        }
      }
    },
    [refreshTomteDetail],
  );
  const focusStage = useCallback((id: string): void => {
    const cur = tomteStageRef.current;
    const next = focusStageTomte(cur, id);
    if (next !== cur) {
      tomteStageRef.current = next;
      setTomteStage(next);
    }
    setSelectedTomteId(id);
  }, []);
  const toggleZoom = useCallback((id: string): void => {
    const cur = tomteStageRef.current;
    const next = toggleZoomStageTomte(cur, id);
    if (next !== cur) {
      tomteStageRef.current = next;
      setTomteStage(next);
    }
  }, []);
  const reorderStage = useCallback((fromId: string, toId: string): void => {
    const cur = tomteStageRef.current;
    const next = reorderStageTomtes(cur, fromId, toId);
    if (next !== cur) {
      tomteStageRef.current = next;
      setTomteStage(next);
    }
  }, []);
  const toggleStageAutoFocus = useCallback((): void => {
    const cur = tomteStageRef.current;
    const next = setStageAutoFocus(cur, !cur.autoFocus);
    if (next !== cur) {
      tomteStageRef.current = next;
      setTomteStage(next);
    }
  }, []);
  // Projects parity: leaving the grid keeps the focused Tomte selected and
  // clears the tiles so the full single-Tomte inspector takes over.
  const exitStageGrid = useCallback((): void => {
    const prev = tomteStageRef.current;
    const next: TomteStageState = {
      ...prev,
      stageIds: [],
      focusedId: null,
      zoomedId: null,
    };
    tomteStageRef.current = next;
    setTomteStage(next);
    if (prev.focusedId !== null) setSelectedTomteId(prev.focusedId);
  }, []);

  // --- Tomtes autotile: <main> drop targets (1-for-1 Projects parity) --------
  // Tiled mode means >= 2 staged tiles filling <main>; below that the rail
  // card drag and the "+" button pair the dropped Tomte with the selected one
  // (enterTomteStageWithPair) so a second Tomte tiles instantly.
  const isTomteTiledMode = mode === "tomte" && tomteStage.stageIds.length >= 2;

  const handleMainDropTomte = useCallback(
    (tid: string): void => {
      setTomteMainDragOver(false);
      const cur = tomteStageRef.current;
      if (isTomteTiledMode) {
        if (cur.stageIds.includes(tid)) {
          focusStage(tid);
        } else {
          addToStage(tid);
        }
        return;
      }
      // Single-Tomte view → tiled: pair with the selected Tomte when there is
      // one; never duplicate the dropped Tomte itself, and never build a
      // broken 1-tile phantom when nothing is selected.
      if (tid === selectedTomteId || selectedTomteId === null) {
        setSelectedTomteId(tid);
        return;
      }
      const res = enterTomteStageWithPair(cur, selectedTomteId, tid);
      if (res.status === "full") {
        flashTomteStage(cur.focusedId ?? cur.stageIds[0] ?? null);
        return;
      }
      tomteStageRef.current = res.state;
      setTomteStage(res.state);
      flashTomteStage(res.flashId);
      setSelectedTomteId(tid);
    },
    [
      isTomteTiledMode,
      selectedTomteId,
      addToStage,
      focusStage,
      flashTomteStage,
    ],
  );

  const onMainTomteDragOver = useCallback(
    (ev: React.DragEvent<HTMLDivElement>): void => {
      // Ref fallback OR MIME: a browser that strips the dataTransfer on
      // dragover must never silently ignore a valid rail Tomte drag.
      if (tomteStageDragRef.current === null && !isTomteDragEvent(ev.dataTransfer)) {
        return;
      }
      ev.preventDefault();
      try {
        ev.dataTransfer.dropEffect = "move";
      } catch {
        // Synthetic drags may not allow dropEffect.
      }
      setTomteMainDragOver(true);
    },
    [],
  );

  const onMainTomteDragLeave = useCallback(
    (ev: React.DragEvent<HTMLDivElement>): void => {
      const next = ev.relatedTarget;
      if (next instanceof Node && ev.currentTarget.contains(next)) return;
      setTomteMainDragOver(false);
    },
    [],
  );

  const onMainTomteDrop = useCallback(
    (ev: React.DragEvent<HTMLDivElement>): void => {
      if (tomteStageDragRef.current === null && !isTomteDragEvent(ev.dataTransfer)) {
        return;
      }
      ev.preventDefault();
      let tid = "";
      try {
        tid = ev.dataTransfer.getData(TOMTE_DRAG_MIME);
      } catch {
        tid = "";
      }
      if (tid === "") tid = tomteStageDragRef.current ?? "";
      if (tid !== "") handleMainDropTomte(tid);
    },
    [handleMainDropTomte],
  );

  // Rail select in tiled mode (reads tomteStageRef synchronously so same-tick
  // exitStageGrid() + selectTomteFromRail(id) never sees a stale tiled closure
  // and never leaves a 1-tile ghost stage):
  // - Already staged: focus it (and if another tile is zoomed, switch zoom to it).
  // - Not staged & room < 8: add + focus it (matching Projects' handleAddTile).
  // - Full (8/8): flash the focused tile without desyncing selection.
  // Outside tiled mode: simply select the Tomte.
  const selectTomteFromRail = useCallback(
    (id: string): void => {
      const cur = tomteStageRef.current;
      if (cur.stageIds.length >= 2) {
        if (cur.stageIds.includes(id)) {
          let next = focusStageTomte(cur, id);
          if (cur.zoomedId !== null && cur.zoomedId !== id) {
            next = { ...next, zoomedId: id };
          }
          if (next !== cur) {
            tomteStageRef.current = next;
            setTomteStage(next);
          }
          setSelectedTomteId(id);
          return;
        }
        if (cur.stageIds.length < MAX_TOMTE_STAGE) {
          addToStage(id);
        } else {
          flashTomteStage(cur.focusedId ?? cur.stageIds[0] ?? null);
        }
        return;
      }
      setSelectedTomteId(id);
    },
    [addToStage, flashTomteStage],
  );

  // Tile a Tomte from the rail: dropping it on <main> (or pressing "+")
  // pairs it with the selected Tomte into the full-bleed grid when not
  // already tiled, otherwise adds a fresh tile (Projects parity).
  const stageTomteFromRail = useCallback(
    (id: string): void => {
      if (isTomteTiledMode) addToStage(id);
      else handleMainDropTomte(id);
    },
    [isTomteTiledMode, addToStage, handleMainDropTomte],
  );

  // Keep focused tile and selectedTomteId strictly in sync while tiled so
  // the docked composer, voice target, and rail highlight never disagree.
  useEffect(() => {
    if (!isTomteTiledMode) return;
    const fid = tomteStage.focusedId;
    if (fid !== null && fid !== selectedTomteId) {
      setSelectedTomteId(fid);
    }
  }, [isTomteTiledMode, tomteStage.focusedId, selectedTomteId]);

  // Auto-focus in Tomte Stage: when enabled, focus a staged tile that gains a
  // brand-new pending hold or question — never stealing focus while the
  // operator is actively typing or has a non-empty draft in the composer.
  useEffect(() => {
    if (!isTomteTiledMode) {
      prevTomteAttentionRef.current = {};
      return;
    }
    const prev = prevTomteAttentionRef.current;
    const nextCounts: Record<string, number> = {};
    let risingTarget: string | null = null;
    for (const sid of tomteStage.stageIds) {
      const t = tomtes.find((x) => x.id === sid);
      const count = t ? (t.pending_holds ?? 0) + (t.pending_questions ?? 0) : 0;
      nextCounts[sid] = count;
      if (
        risingTarget === null &&
        prev[sid] !== undefined &&
        count > prev[sid] &&
        sid !== tomteStage.focusedId
      ) {
        risingTarget = sid;
      }
    }
    prevTomteAttentionRef.current = nextCounts;
    if (!tomteStage.autoFocus || risingTarget === null) return;
    const activeEl =
      typeof document !== "undefined" ? document.activeElement : null;
    const typingInComposer =
      activeEl instanceof HTMLElement &&
      activeEl.matches("[data-tomte-stage-talk-input], [data-tomte-talk-input]");
    const focusedDraft =
      tomteStage.focusedId !== null
        ? loadDraft(`tomte:${tomteStage.focusedId}`).trim()
        : "";
    if (typingInComposer || focusedDraft !== "") return;
    focusStage(risingTarget);
  }, [
    isTomteTiledMode,
    tomteStage.autoFocus,
    tomteStage.stageIds,
    tomteStage.focusedId,
    tomtes,
    focusStage,
  ]);

  // Drop tiles whose Tomtes vanished (deleted/archived). Gated on
  // `tomtesLoaded`: before the first /api/v1/tomtes resolves, `tomtes` is the
  // pre-load empty array and pruning against it would wipe the persisted
  // stage layout on EVERY page load. If pruning collapses 2+ tiles down to 1
  // survivor, hand selection to that survivor cleanly.
  useEffect(() => {
    if (!tomtesLoaded) return;
    const valid = new Set(tomtes.map((t) => t.id));
    const prev = tomteStageRef.current;
    const survivors = prev.stageIds.filter((id) => valid.has(id));
    const next = pruneMissingTomtes(prev, valid);
    if (next !== prev) {
      tomteStageRef.current = next;
      setTomteStage(next);
      if (prev.stageIds.length >= 2 && survivors.length === 1) {
        setSelectedTomteId(survivors[0]);
      }
    }
  }, [tomtes, tomtesLoaded]);
  useEffect(() => {
    saveTomteStageState(tomteStage);
  }, [tomteStage]);

  // --- Lane capacity / telemetry refresh key --------------------------------
  const [laneRefreshKey, setLaneRefreshKey] = useState(0);
  const runningCount = useMemo(
    () =>
      Object.values(live).filter(
        (s) => s !== null && s !== undefined && s.session !== null,
      ).length,
    [live],
  );
  useEffect(() => {
    setLaneRefreshKey((k) => k + 1);
  }, [runningCount]);
  useEffect(() => {
    setLaneRefreshKey((k) => k + 1);
  }, [tomtes.length]);

  // --- Projects/Chat voice playback (auto-speak + barge-in) --------------------
  const [chatAutoSpeak, setChatAutoSpeak] = useState<boolean>(() =>
    loadAutoSpeakPreference(),
  );
  const [chatVoiceSummarize, setChatVoiceSummarize] = useState<boolean>(() =>
    loadVoiceSummarizePref(),
  );
  const [chatSpeaking, setChatSpeaking] = useState(false);
  const chatPlayerRef = useRef<VoicePlaybackController | null>(null);
  const chatAutoSpeakTrackerRef = useRef(new AutoSpeakTracker());
  const [chatVoice, setChatVoice] = useState<string>(() =>
    loadPreferredVoice(CHAT_VOICE_KEY),
  );
  const chatVoiceOptionsRef = useRef<VoiceOption[]>([]);
  const [chatVoiceOptions, setChatVoiceOptions] = useState<VoiceOption[]>([]);
  if (!chatPlayerRef.current) {
    chatPlayerRef.current = new VoicePlaybackController((next) => {
      setChatSpeaking(next);
    });
  }
  // Audit #2 P2: stop TTS playback cleanly on unmount so navigating away
  // mid-speech never leaves audio (and the speaking flag) orphaned.
  useEffect(() => {
    return () => {
      chatPlayerRef.current?.stop();
    };
  }, []);

  // Voice list: fetched once so Kit can pick the TTS voice for Projects &
  // Chat from the Composer/ChatWorkspace picker; offline degrades to an empty
  // list (VoiceControls shows its offline chip).
  useEffect(() => {
    const abort = new AbortController();
    fetchVoices(abort.signal)
      .then((res) => {
        const list = res.voices ?? [];
        chatVoiceOptionsRef.current = list;
        setChatVoiceOptions(list);
      })
      .catch(() => {
        // voice server offline: picker stays empty, default voice is used.
      });
    return () => abort.abort();
  }, []);

  const toggleChatAutoSpeak = useCallback((next: boolean): void => {
    setChatAutoSpeak(next);
    saveAutoSpeakPreference(next);
    if (!next) {
      chatPlayerRef.current?.stop();
      setChatSpeaking(false);
    }
  }, []);
  const toggleChatVoiceSummarize = useCallback((next: boolean): void => {
    setChatVoiceSummarize(next);
    saveVoiceSummarizePref(next);
  }, []);
  const stopChatSpeaking = useCallback((): void => {
    chatPlayerRef.current?.stop();
    setChatSpeaking(false);
  }, []);
  const handleChangeChatVoice = useCallback((voiceId: string): void => {
    setChatVoice(voiceId);
    savePreferredVoice(CHAT_VOICE_KEY, voiceId);
  }, []);

  const chatThreadId =
    mode === "chat" ? selectedChatId : mode === "projects" ? selectedThread : null;
  const chatThreadMessages = chatThreadId
    ? (msgs[chatThreadId]?.messages ?? EMPTY_MESSAGES)
    : EMPTY_MESSAGES;

  // Auto-speak only NEW finalized assistant replies: AutoSpeakTracker seeds
  // every message id present when the thread first loads (and on thread
  // switch), so history is never spoken — and unlike the old seed-key
  // approach, a fresh reply is returned for speak() instead of being
  // silently re-seeded.
  useEffect(() => {
    const tid = chatThreadId;
    if (tid === null) {
      chatAutoSpeakTrackerRef.current.reset();
      return;
    }
    const loaded = msgs[tid] !== undefined && msgs[tid] !== null;
    const next = chatAutoSpeakTrackerRef.current.observe(
      tid,
      loaded,
      chatThreadMessages,
      chatAutoSpeak,
    );
    if (next !== null) {
      const voice = chatVoice || undefined;
      void chatPlayerRef.current
        ?.speak(next, voice, { summarize: chatVoiceSummarize })
        .catch((err) => console.warn("[voice] tts playback failed:", err));
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [
    chatThreadMessages,
    chatAutoSpeak,
    chatVoiceSummarize,
    chatThreadId,
    msgs,
    chatVoice,
  ]);

  useEffect(() => {
    if (mode !== "tomte" || selectedTomteId === null) return;
    void refreshTomteDetail(selectedTomteId);
  }, [mode, selectedTomteId, refreshTomteDetail]);

  // Hydrate messages/held/questions for the active Tomte AND every staged
  // Tomte backing thread (Projects autotile hydration parity), so unfocused
  // tiles stay live and never jump heights or show stale lines when clicked.
  const tomteHydrationKey = useMemo(() => {
    if (mode !== "tomte") return "";
    const tids = new Set<string>();
    if (activeTomteThreadId) tids.add(activeTomteThreadId);
    if (isTomteTiledMode) {
      for (const sid of tomteStage.stageIds) {
        const st = tomtes.find((t) => t.id === sid);
        if (st?.thread_id) tids.add(st.thread_id);
      }
    }
    return Array.from(tids).sort().join(",");
  }, [mode, activeTomteThreadId, isTomteTiledMode, tomteStage.stageIds, tomtes]);

  useEffect(() => {
    if (tomteHydrationKey === "") return;
    const ac = new AbortController();
    const { signal } = ac;
    for (const tid of tomteHydrationKey.split(",")) {
      void refreshMessages(tid, signal);
      void refreshHeld(tid, signal);
      void refreshQuestions(tid, signal);
    }
    return () => {
      ac.abort();
    };
  }, [tomteHydrationKey, refreshMessages, refreshHeld, refreshQuestions]);

  useEffect(() => {
    setApprovedDesignArtifact(null);
  }, [selectedThread]);

  // --- mutations ------------------------------------------------------------

  const createProject = async (
    path: string,
    model: string,
    flags: {
      git_init_confirmed?: boolean;
      git_init_declined?: boolean;
      repo_url?: string;
      endpoint_id?: string;
    },
  ): Promise<string | null> =>
    runAddProjectFlow(
      {
        createProject: (p, opts) => api.createProject(p, opts),
        createThread: (pid, title, modelOverride, ws, harnessId, endpointId) =>
          api.createThread(pid, title, modelOverride, ws, harnessId, endpointId),
        upsertProject: (created) => {
          setProjects((prev) => {
            const list = prev ?? [];
            const idx = list.findIndex((p) => p.id === created.id);
            if (idx === -1) return [...list, created];
            const next = list.slice();
            next[idx] = created;
            return next;
          });
        },
        upsertThread: (projectId, createdThread) => {
          threadTitlesRef.current[createdThread.id] =
            threadDisplayTitle(createdThread);
          const curList = threadsRef.current[projectId] ?? [];
          threadsRef.current = {
            ...threadsRef.current,
            [projectId]: [
              createdThread,
              ...curList.filter((t) => t.id !== createdThread.id),
            ],
          };
          setThreads((prev) => {
            const list = prev[projectId] ?? [];
            const without = list.filter((t) => t.id !== createdThread.id);
            return { ...prev, [projectId]: [createdThread, ...without] };
          });
        },
        exitTiledModeIfActive: () => {
          setAutotile((prev) =>
            prev.tileIds.length >= 2 ? exitTiledMode(prev) : prev,
          );
        },
        pinThreadSelection: (projectId, threadId) => {
          pinnedThreadSelectionRef.current = { projectId, threadId };
        },
        selectProject: (projectId) => setSelectedProject(projectId),
        selectThread: (threadId) => setSelectedThread(threadId),
        switchToProjectsMode: (threadId) => {
          switchMode("projects", threadId ? { threadId } : undefined);
        },
        closeModal: () => {
          setGitChoice(null);
          setGitChoiceModel("");
          setGitChoiceEndpointId(undefined);
          setGitChoiceError(null);
          setRailForm(null);
        },
        openGitChoice: (p, m, epId) => {
          setGitChoice(p);
          setGitChoiceModel(m);
          setGitChoiceEndpointId(epId);
          setGitChoiceError(null);
          setRailForm("project");
        },
        setBanner,
        refreshAll,
      },
      {
        path,
        model,
        endpointId: flags.endpoint_id,
        git_init_confirmed: flags.git_init_confirmed,
        git_init_declined: flags.git_init_declined,
        repo_url: flags.repo_url,
      },
    );

  const archiveProject = async (id: string): Promise<void> => {
    try {
      await api.archiveProject(id);
      await refreshAll();
    } catch (e) {
      fail(e);
    }
  };

  const createThread = async (
    projectId: string,
    title: string,
    model: string,
    workspaceStrategy?: WorkspaceStrategy,
    harnessId?: string,
  ): Promise<void> => {
    try {
      const th = await api.createThread(
        projectId,
        title,
        model || undefined,
        workspaceStrategy,
        harnessId,
      );
      setSelectedProject(projectId);
      setSelectedThread(th.id);
      setRailForm(null);
      await refreshThreads(projectId);
    } catch (e) {
      fail(e);
    }
  };

  const archiveThread = async (
    projectId: string,
    id: string,
  ): Promise<void> => {
    try {
      await api.archiveThread(id);
      if (selectedThread === id) {
        setSelectedThread(null);
      }
      await refreshThreads(projectId);
    } catch (e) {
      fail(e);
    }
  };

  const unarchiveProject = async (id: string): Promise<void> => {
    try {
      await api.unarchiveProject(id);
      setSelectedProject(id);
      await refreshAll();
    } catch (e) {
      fail(e);
    }
  };

  // Delete is confirmed in the row (two clicks). The server refuses a
  // running thread, or one with task threads, loudly; nothing is removed.
  const deleteThread = async (projectId: string, id: string): Promise<void> => {
    try {
      await api.deleteThread(id);
      if (selectedThread === id) {
        setSelectedThread(null);
      }
      streamsRef.current.get(id)?.close();
      streamsRef.current.delete(id);
      liveStore.clearThread(id);
      setBanner(null);
      await refreshThreads(projectId);
    } catch (e) {
      fail(e);
    }
  };

  // Restore puts the thread back under its project and leaves it open.
  const unarchiveThread = async (
    projectId: string,
    id: string,
  ): Promise<void> => {
    try {
      await api.unarchiveThread(id);
      setSelectedProject(projectId);
      setSelectedThread(id);
      setBanner(null);
      await refreshThreads(projectId);
    } catch (e) {
      fail(e);
    }
  };

  // Scheduled task delete from the SCHEDULED sidebar (confirmed in the row
  // via two clicks). Updates the sidebar state immediately: removes the
  // task from every project's task list and refreshes threads (the backend
  // auto-archives the orphaned 0-turn dedicated thread on delete).
  const deleteScheduledTaskRow = async (
    taskId: string,
    projectId?: string,
  ): Promise<void> => {
    try {
      await api.deleteScheduledTask(taskId);
      setScheduledTasks((m) => {
        const next: Record<string, ScheduledTask[]> = {};
        for (const [pid, list] of Object.entries(m)) {
          next[pid] = list.filter((task) => task.id !== taskId);
        }
        return next;
      });
      const targetProjectId = projectId || selectedProject;
      if (targetProjectId) {
        await refreshThreads(targetProjectId);
      }
      await refreshAll();
    } catch (e) {
      fail(e);
    }
  };

  // Rail dock (Task 9.6): persist the operator's choice; the activity pane
  // docks opposite and is a pull-out (closed by default).
  const setDock = (d: RailDock): void => {
    setRailDock(d);
    try {
      localStorage.setItem(RAIL_DOCK_KEY, d);
    } catch {
      // storage unavailable — the in-memory choice still applies this session
    }
  };

  // Drag-reorder (Task 9.6): the drop sends the full visible order, archived
  // projects included. The server renumbers sort_key and the list reads it.
  // Leaving an archived row out used to keep its old key and pin it. A
  // failed reorder is a loud banner and the previous order returns.
  const reorderProjects = async (order: string[]): Promise<void> => {
    const previous = projects;
    if (previous !== null) {
      const byId = new Map(previous.map((p) => [p.id, p]));
      const next: Project[] = [];
      order.forEach((id, i) => {
        const p = byId.get(id);
        if (p) next.push({ ...p, sort_key: i });
      });
      setProjects(next);
    }
    try {
      const ps = await api.reorderProjects(order);
      setProjects(ps);
      setBanner(null);
    } catch (e) {
      if (previous !== null) setProjects(previous);
      fail(e);
    }
  };

  const onProjectDragStart = (ev: React.DragEvent, id: string): void => {
    dragProjectRef.current = id;
    setDragProject(id);
    // Without setData, Chromium shows the ghost and then refuses the drop.
    // A synthetic drag (the rail test) can reject setData; the ref still
    // carries the id for that path.
    try {
      ev.dataTransfer.effectAllowed = "move";
      ev.dataTransfer.setData("text/plain", id);
    } catch {
      // The ref is the fallback.
    }
  };
  const onProjectDragOver = (ev: React.DragEvent, id: string): void => {
    ev.preventDefault();
    try {
      ev.dataTransfer.dropEffect = "move";
    } catch {
      // Synthetic drags may not allow dropEffect. preventDefault is enough.
    }
    if (id !== dragProjectRef.current) setDragOver(id);
  };
  const onProjectDragEnd = (): void => {
    setDragProject(null);
    setDragOver(null);
    // drop is specified to run before dragend, but keep the id until this
    // turn's handlers finish so a late drop can still read it.
    queueMicrotask(() => {
      dragProjectRef.current = null;
    });
  };
  const onProjectDrop = (ev: React.DragEvent, id: string): void => {
    ev.preventDefault();
    setDragOver(null);
    let fromTransfer = "";
    try {
      fromTransfer = ev.dataTransfer.getData("text/plain");
    } catch {
      fromTransfer = "";
    }
    const dragged = fromTransfer !== "" ? fromTransfer : dragProjectRef.current;
    dragProjectRef.current = null;
    setDragProject(null);
    if (dragged === null || dragged === id || projects === null) return;
    const order = projects.map((p) => p.id);
    const from = order.indexOf(dragged);
    const to = order.indexOf(id);
    if (from < 0 || to < 0) return;
    order.splice(from, 1);
    order.splice(to, 0, dragged);
    void reorderProjects(order);
  };
  // Threads sit in the same cluster as the row. A drop there is not a
  // reorder onto that project — otherwise an open thread list swallows the
  // drag and the move never lands.
  const dragOnProjectRow = (ev: React.DragEvent): boolean => {
    const el = ev.target instanceof Element ? ev.target : null;
    return el !== null && el.closest(".threads") === null;
  };

  // The composer's send (Task 9.5): one turn of the durable conversation.
  // The selectors (endpoint, model, effort, access) live on the thread — a
  // send carries no per-turn overrides; the server snapshots the thread's
  // current selectors onto the turn.
  const sendMessage = async (
    threadId: string,
    text: string,
    attachments: MessageAttachment[],
    mode?: "steer" | "queue",
  ): Promise<boolean> => {
    const attachmentIds = attachments.map((a) => a.id);
    const isRunning = liveStore.getSession(threadId)?.status === "running";
    const nowIso = new Date().toISOString();
    // The draft was consumed by the send: bump the rev so every surface
    // reading loadDraft (including the tiled composer's "draft saved" chip)
    // re-renders without the stale draft.
    setDraftRev((r) => r + 1);

    if (isRunning && attachmentIds.length === 0) {
      const optQueueId = `opt_q_${Date.now()}_${++optimisticSeq}`;
      const optItem: QueuedMessage = {
        id: optQueueId,
        thread_id: threadId,
        position: (queued[threadId]?.length ?? 0) + 1,
        text,
        // Stage F: a running send queues by default; steer is explicit.
        mode: mode === "steer" ? "steer" : "queue",
        status: "pending",
        created_at: nowIso,
        updated_at: nowIso,
      };
      setQueued((m) => ({
        ...m,
        [threadId]: [...(m[threadId] ?? []), optItem],
      }));
      try {
        const ses = await api.postMessage(threadId, text, [], mode);
        clearDraft(`project:${threadId}`);
        setBanner(null);
        if (ses.queued) {
          void refreshQueue(threadId);
        } else {
          setQueued((m) => ({
            ...m,
            [threadId]: (m[threadId] ?? []).filter((q) => q.id !== optQueueId),
          }));
          void refreshMessages(threadId);
        }
        return true;
      } catch (e) {
        setQueued((m) => ({
          ...m,
          [threadId]: (m[threadId] ?? []).filter((q) => q.id !== optQueueId),
        }));
        fail(e);
        return false;
      }
    }

    let matchedThread: Thread | undefined;
    let matchedPid: string | undefined;
    for (const [pid, ts] of Object.entries(threads)) {
      const th = ts.find((t) => t.id === threadId);
      if (th !== undefined) {
        matchedThread = th;
        matchedPid = pid;
        break;
      }
    }

    const seq = ++optimisticSeq;
    const optTurnId = `opt_turn_${Date.now()}_${seq}`;
    const optMsgId = `opt_msg_${Date.now()}_${seq}`;
    const optGen = (msgsGenRef.current[threadId] ?? 0) + 1;
    msgsGenRef.current[threadId] = optGen;

    const optTurn: TurnView = {
      id: optTurnId,
      session_id: null,
      endpoint_id: matchedThread?.endpoint_id ?? "",
      model: matchedThread?.model_override ?? "",
      effort: matchedThread?.effort ?? null,
      access_mode: matchedThread?.access_mode ?? "standard",
      state: "running",
      started_at: nowIso,
      finished_at: null,
      tool_lines: [],
      harness_id: matchedThread?.harness_id ?? null,
    };
    const optMsg: MessageView = {
      id: optMsgId,
      turn_id: optTurnId,
      role: "user",
      text,
      attachments: attachments.length > 0 ? attachments : null,
      created_at: nowIso,
    };
    setMsgs((m) => {
      const prev = m[threadId] ?? {
        thread_id: threadId,
        turns: [],
        messages: [],
      };
      return setCappedMsgs(
        m,
        threadId,
        {
          ...prev,
          turns: [...prev.turns, optTurn],
          messages: [...prev.messages, optMsg],
        },
        selectedThreadRef.current,
      );
    });

    try {
      const ses = await api.postMessage(threadId, text, attachmentIds, mode);
      clearDraft(`project:${threadId}`);
      setBanner(null);
      if (
        matchedPid !== undefined &&
        matchedThread !== undefined &&
        matchedThread.title === `thread ${matchedThread.id}`
      ) {
        void refreshThreads(matchedPid);
      }
      if (ses.queued) {
        setMsgs((m) => {
          const prev = m[threadId];
          if (!prev) return m;
          return {
            ...m,
            [threadId]: {
              ...prev,
              turns: prev.turns.filter((t) => t.id !== optTurnId),
              messages: prev.messages.filter((msg) => msg.id !== optMsgId),
            },
          };
        });
        void refreshQueue(threadId);
      } else if ((msgsGenRef.current[threadId] ?? 0) === optGen) {
        // Hydrate the durable turn in the background if session_started has
        // not already kicked off a fresher hydration.
        void refreshMessages(threadId);
      }
      return true;
    } catch (e) {
      setMsgs((m) => {
        const prev = m[threadId];
        if (!prev) return m;
        return {
          ...m,
          [threadId]: {
            ...prev,
            turns: prev.turns.filter((t) => t.id !== optTurnId),
            messages: prev.messages.filter((msg) => msg.id !== optMsgId),
          },
        };
      });
      fail(e);
      return false;
    }
  };

  // Selector changes PATCH the thread: they apply to the NEXT turn; a
  // running turn holds the snapshot taken when it started (contract:
  // a later PATCH changes the next prompt, never a running one).
  const patchThreadSelectors = async (
    threadId: string,
    body: Record<string, unknown>,
  ): Promise<void> => {
    try {
      const th = await api.patchThread(threadId, body);
      setThreads((m) => ({
        ...m,
        [th.project_id]: (m[th.project_id] ?? []).map((t) =>
          t.id === th.id ? th : t,
        ),
      }));
      setBanner(null);
    } catch (e) {
      fail(e);
    }
  };

  // The picker's refresh: probe one endpoint now (the 502's error is the
  // loud path), then re-list so the row carries the fresh state.
  const refreshEndpointProbe = async (id: string): Promise<void> => {
    try {
      await api.refreshEndpointModels(id);
    } catch (e) {
      fail(e);
    }
    await loadEndpoints();
  };

  // Connect an OpenAI-compatible base (LiteLLM is the usual one) and point
  // this thread at it. The probe runs on create; the lane list is whatever
  // /v1/models returned. The key, when given, stays in the OS keychain.
  const connectEndpoint = async (
    threadId: string,
    name: string,
    url: string,
    key: string,
  ): Promise<void> => {
    const ep = await api.createEndpoint({
      name,
      base_url: url,
      ...(key.trim() !== "" ? { api_key: key.trim() } : {}),
    });
    await loadEndpoints();
    await patchThreadSelectors(threadId, { endpoint_id: ep.id, model: "" });
  };

  // Record the operator's verdict on a pending hold (policy contract §7):
  // the decision is what unblocks the session's blocked Decide; the
  // held_resolved frame this POST produces reconciles the card, and the
  // explicit re-fetch covers the frame-less edge (a double-click's 409
  // banner is the loud path, not a silent one).
  const decideHeld = useCallback(
    async (
      tid: string,
      decisionId: string,
      body: {
        verdict: "approve" | "reject" | "modify";
        reason?: string;
        modified_args?: Record<string, unknown>;
        grant?: string;
      },
    ): Promise<boolean> => {
      try {
        await api.decide(tid, decisionId, body);
        setBanner(null);
        // The draft was consumed by the send: re-count it so the focused
        // tile's "draft saved" chip clears live.
        setDraftRev((r) => r + 1);
        void refreshHeld(tid);
        if (body.grant) {
          void refreshLeases(tid);
        }
        return true;
      } catch (e) {
        fail(e);
        return false;
      }
    },
    [fail, refreshHeld, refreshLeases],
  );

  const stopSession = async (sessionId: string): Promise<void> => {
    try {
      await api.stopSession(sessionId);
      setBanner(null);
    } catch (e) {
      if (isAlreadyTerminalStopError(e)) {
        // Reconcile stale working state: the session already ended on the
        // server, so clear it from liveStore + cached thread/chat state and
        // re-hydrate fresh server truth instead of leaving a stuck badge.
        const affectedThreads = new Set<string>(
          liveStore.clearSessionById(sessionId),
        );
        const affectedProjects = new Set<string>();
        for (const [pid, list] of Object.entries(threadsRef.current)) {
          for (const t of list) {
            if (t.session?.id === sessionId) {
              affectedThreads.add(t.id);
              affectedProjects.add(pid);
            }
          }
        }
        setThreads((prev) => {
          let changed = false;
          const next: Record<string, Thread[]> = {};
          for (const [pid, list] of Object.entries(prev)) {
            let listChanged = false;
            const mapped = list.map((t) => {
              if (t.session?.id !== sessionId) return t;
              listChanged = true;
              return { ...t, session: null };
            });
            if (listChanged) {
              changed = true;
              next[pid] = mapped;
            } else {
              next[pid] = list;
            }
          }
          return changed ? next : prev;
        });
        setChats((prev) => {
          if (!prev.some((c) => c.session?.id === sessionId)) return prev;
          return prev.map((c) =>
            c.session?.id === sessionId ? { ...c, session: null } : c,
          );
        });
        for (const pid of affectedProjects) {
          void refreshThreads(pid);
        }
        if (affectedProjects.size === 0 && selectedProjectRef.current) {
          void refreshThreads(selectedProjectRef.current);
        }
        for (const tid of affectedThreads) {
          void refreshMessages(tid);
        }
        setBanner(null);
        return;
      }
      fail(e);
    }
  };

  const project = projects?.find((p) => p.id === selectedProject) ?? null;
  const projectThreads = project ? (threads[project.id] ?? []) : [];
  const allLoadedThreads = useMemo(
    () => Object.values(threads).flat(),
    [threads],
  );
  const thread = projectThreads.find((t) => t.id === selectedThread) ?? null;
  const liveState = thread ? live[thread.id] : undefined;

  // --- Stage data maps (held / running / question counts / previews) ----------
  const heldByThread = useMemo(() => {
    const map: Record<string, DecisionRecord[]> = {};
    for (const [tid, s] of Object.entries(live)) {
      const records = s?.heldRecords;
      if (records && records.length > 0) map[tid] = records;
    }
    return map;
  }, [live]);
  const runningByThread = useMemo(() => {
    const map: Record<string, boolean> = {};
    for (const [tid, s] of Object.entries(live)) {
      if (s && s.session) map[tid] = true;
    }
    return map;
  }, [live]);
  const questionCountsByThread = useMemo(() => {
    const map: Record<string, number> = {};
    for (const [tid, list] of Object.entries(userQuestions)) {
      const pending = (list ?? []).filter((q) => q.status === "pending").length;
      if (pending > 0) map[tid] = pending;
    }
    return map;
  }, [userQuestions]);
  const tomtePreviews = useMemo(() => {
    const map: Record<
      string,
      Array<{ id: string; role: string; text: string; kind?: string }>
    > = {};
    for (const t of tomtes) {
      const tid = t.thread_id;
      if (!tid || map[tid]) continue;
      const list = msgs[tid]?.messages;
      if (!list || list.length === 0) continue;
      map[tid] = buildTomteTilePreview(list, 12);
    }
    return map;
  }, [tomtes, msgs]);

  // --- Tomte TTS playback is owned solely by TomteWorkspace (single owner:
  // no double-audio echo). `speakingTomteId` is currently unused by the
  // hero sprite (TomteWorkspace drives its own speaking state internally).
  const [speakingTomteId] = useState<string | null>(null);

  // --- Multi-Stream Autotile cockpit handlers -------------------------------
  // In tiled mode the focused tile drives selectedThread (the sync effect
  // keeps the two consistent), so `thread` below is always the composer
  // target: the same single-stream selection logic, retargeted.
  useEffect(() => {
    autotileFocusedIdRef.current = isTiledMode ? autotile.focusedId : null;
  }, [isTiledMode, autotile.focusedId]);

  const findThreadProject = useCallback(
    (tid: string): string | null => {
      for (const [pid, list] of Object.entries(threads)) {
        if (list.some((t) => t.id === tid)) return pid;
      }
      return null;
    },
    [threads],
  );

  const flashTile = useCallback((tid: string): void => {
    // Max 1 flash per thread: one flash every 2s at most, and never two at
    // once. The rail's row click uses this; the grid pane never flashes.
    const now = Date.now();
    const last = lastFlashAtRef.current[tid] ?? 0;
    if (now - last < 2000) return;
    lastFlashAtRef.current[tid] = now;
    setFlashTileId(tid);
    if (flashTimerRef.current !== null)
      window.clearTimeout(flashTimerRef.current);
    flashTimerRef.current = window.setTimeout(() => setFlashTileId(null), 900);
  }, []);

  useEffect(
    () => () => {
      if (flashTimerRef.current !== null)
        window.clearTimeout(flashTimerRef.current);
    },
    [],
  );

  // Focus an existing tile (rail badge click / row click): never duplicates.
  const focusExistingTile = useCallback(
    (tid: string): void => {
      setAutotile((prev) => focusTile(prev, tid));
      const pid = findThreadProject(tid);
      if (pid !== null && pid !== selectedProject) setSelectedProject(pid);
      setSelectedThread(tid);
      flashTile(tid);
    },
    [findThreadProject, selectedProject, flashTile],
  );

  // Add a thread to the grid: pairs with the current selection on the first
  // add, appends afterwards; at the cap nothing happens (the rail hides the
  // button then). Focus lands on the new tile. With NO thread selected, a lone
  // tile would be a phantom #1 badge with no grid to show, so the add simply
  // selects the thread in single-stream mode instead.
  const handleAddTile = useCallback(
    (tid: string): void => {
      if (autotile.tileIds.includes(tid)) {
        focusExistingTile(tid);
        return;
      }
      if (autotile.tileIds.length >= MAX_AUTOTILE_PANES) return;
      const pid = findThreadProject(tid);
      if (pid !== null && pid !== selectedProject) setSelectedProject(pid);
      const focused = autotile.focusedId;
      if (!isTiledMode && selectedThread === null) {
        setSelectedThread(tid);
        return;
      }
      setAutotile((prev) => {
        const res =
          prev.tileIds.length === 0 && focused !== null
            ? enterTiledWithPair(prev, focused, tid)
            : addTile(prev, tid);
        return res.state;
      });
    },
    [
      autotile.tileIds,
      autotile.focusedId,
      isTiledMode,
      selectedThread,
      findThreadProject,
      selectedProject,
      focusExistingTile,
    ],
  );

  // Drop a sidebar thread onto <main>: in single-stream mode promotes
  // [selected, dropped] into the grid; in tiled mode focuses or adds.
  const handleMainDropThread = useCallback(
    (tid: string): void => {
      setAutotileMainDragOver(false);
      const pid = findThreadProject(tid);
      if (pid !== null && pid !== selectedProject) setSelectedProject(pid);
      if (isTiledMode) {
        if (autotile.tileIds.includes(tid)) {
          focusExistingTile(tid);
        } else {
          handleAddTile(tid);
        }
        return;
      }
      // Single stream → tiled: pair with the selected thread when there is
      // one; never duplicate the dropped thread itself.
      if (tid === selectedThread) {
        // Dropping the very thread you are looking at just focuses it.
        setSelectedThread(tid);
        return;
      }
      const focused = selectedThread;
      if (focused === null) {
        // Nothing selected to pair with: selecting the dropped thread beats a
        // lone 1-tile phantom #1 badge with no grid behind it.
        setSelectedThread(tid);
        return;
      }
      setAutotile((prev) => {
        const res = !prev.tileIds.includes(tid)
          ? enterTiledWithPair(prev, focused, tid)
          : { status: "duplicate" as const, state: focusTile(prev, tid) };
        return res.state;
      });
      setSelectedThread(tid);
    },
    [
      findThreadProject,
      selectedProject,
      isTiledMode,
      autotile.tileIds,
      selectedThread,
      focusExistingTile,
      handleAddTile,
    ],
  );

  const onMainDragOver = useCallback(
    (ev: React.DragEvent<HTMLDivElement>): void => {
      if (!isThreadDragEvent(ev.dataTransfer.types)) return;
      ev.preventDefault();
      try {
        ev.dataTransfer.dropEffect = "move";
      } catch {
        // Synthetic drags may not allow dropEffect.
      }
      setAutotileMainDragOver(true);
    },
    [],
  );

  const onMainDragLeave = useCallback(
    (ev: React.DragEvent<HTMLDivElement>): void => {
      const next = ev.relatedTarget;
      if (next instanceof Node && ev.currentTarget.contains(next)) return;
      setAutotileMainDragOver(false);
    },
    [],
  );

  const onMainDrop = useCallback(
    (ev: React.DragEvent<HTMLDivElement>): void => {
      if (!isThreadDragEvent(ev.dataTransfer.types)) return;
      ev.preventDefault();
      const tid = readThreadDragId(
        (mime) => ev.dataTransfer.getData(mime),
        autotileDragRef.current,
      );
      autotileDragRef.current = null;
      if (tid !== null) handleMainDropThread(tid);
    },
    [handleMainDropThread],
  );

  const onThreadDragStart = useCallback(
    (ev: React.DragEvent, tid: string): void => {
      autotileDragRef.current = tid;
      try {
        ev.dataTransfer.effectAllowed = "move";
        ev.dataTransfer.setData(AUTOTILE_DRAG_MIME, tid);
        ev.dataTransfer.setData("text/plain", tid);
      } catch {
        // Synthetic drag (tests): the ref still carries the id.
      }
    },
    [],
  );

  const onThreadDragEnd = useCallback(() => {
    setAutotileMainDragOver(false);
    queueMicrotask(() => {
      autotileDragRef.current = null;
    });
  }, []);

  const threadHasOwnSubagents = useCallback(
    (tid: string): boolean =>
      (childTasks[tid]?.length ?? 0) > 0 ||
      allLoadedThreads.some((t) => t.launched_by_thread_id === tid),
    [childTasks, allLoadedThreads],
  );
  const swarmParentId = thread
    ? thread.parent_thread_id
      ? thread.parent_thread_id
      : thread.launched_by_thread_id &&
          !threadHasOwnSubagents(thread.id) &&
          allLoadedThreads.some((t) => t.id === thread.launched_by_thread_id)
        ? thread.launched_by_thread_id
        : thread.id
    : null;
  const swarmParentThread = swarmParentId
    ? (allLoadedThreads.find((t) => t.id === swarmParentId) ?? thread)
    : null;
  const swarmParentRunning =
    swarmParentId && swarmParentThread
      ? isThreadWorking(live, swarmParentThread)
      : swarmParentId
        ? isSessionWorking(live[swarmParentId]?.session)
        : false;
  const backToMainId = thread
    ? thread.parent_thread_id || thread.launched_by_thread_id || null
    : null;
  const backToMainThread = backToMainId
    ? (allLoadedThreads.find((t) => t.id === backToMainId) ?? null)
    : null;
  const childTitlesById = useMemo(() => {
    const map: Record<string, string> = {};
    for (const pt of allLoadedThreads) {
      if ((pt.parent_thread_id || pt.launched_by_thread_id) && pt.title) {
        map[pt.id] = pt.title;
      }
    }
    return map;
  }, [allLoadedThreads]);
  const swarmChildTasks = useMemo(() => {
    const parentId = swarmParentId;
    if (!parentId) return [];
    const threadById = new Map<string, Thread>();
    for (const t of allLoadedThreads) {
      threadById.set(t.id, t);
    }
    const threadWorkState = (tid: string, th?: Thread) => {
      const tLive = tid ? live[tid] : undefined;
      const tSession = tLive?.session ?? th?.session ?? null;
      const sessionWorking = isSessionWorking(tSession);
      const held = tLive?.held === true;
      const hasQueued =
        (tid ? (queued[tid]?.length ?? 0) : 0) > 0 ||
        (th?.queued_message_count ?? 0) > 0;
      const hasPendingQ = (th?.pending_question_count ?? 0) > 0;
      const hasActiveChild = tid
        ? (childTasks[tid] ?? []).some(
            (c) => c.state === "queued" || c.state === "running",
          )
        : false;
      const active =
        sessionWorking || held || hasQueued || hasPendingQ || hasActiveChild;
      const onlyQueued =
        !sessionWorking &&
        !held &&
        !hasPendingQ &&
        !hasActiveChild &&
        hasQueued;
      const startedAt =
        tLive?.session?.started_at || th?.session?.started_at || "";
      return { active, onlyQueued, session: tSession, startedAt };
    };

    const baseRaw = childTasks[parentId] ?? [];
    const base: ChildTask[] = baseRaw.map((ct) => {
      if (ct.state === "queued" || ct.state === "running") {
        return ct;
      }
      if (!ct.child_thread_id) {
        return ct;
      }
      const ctThread = threadById.get(ct.child_thread_id);
      const work = threadWorkState(ct.child_thread_id, ctThread);
      if (!work.active) {
        return ct;
      }
      return {
        ...ct,
        state: work.onlyQueued ? "queued" : "running",
        child_session_id: work.session?.id || ct.child_session_id,
        model: work.session?.model || ct.model,
        created_at: work.startedAt || ct.created_at,
        updated_at: work.startedAt || ct.updated_at,
      };
    });

    const seenThreadIds = new Set(base.map((ct) => ct.child_thread_id));
    const extra: ChildTask[] = [];
    for (const lt of allLoadedThreads) {
      if (seenThreadIds.has(lt.id)) {
        continue;
      }
      const isLaunched = lt.launched_by_thread_id === parentId;
      const isDirectChild = lt.parent_thread_id === parentId;
      if (!isLaunched && !isDirectChild) {
        continue;
      }
      const work = threadWorkState(lt.id, lt);
      if (!isLaunched && !work.active) {
        continue;
      }
      extra.push({
        id: `${isLaunched ? "launched" : "child"}:${lt.id}`,
        parent_thread_id: parentId,
        parent_session_id: "",
        project_id: lt.project_id,
        child_thread_id: lt.id,
        child_session_id: work.session?.id ?? "",
        prompt: lt.title,
        state: work.active ? (work.onlyQueued ? "queued" : "running") : "done",
        model: work.session?.model || lt.model_override || "",
        worktree_path: lt.worktree_path,
        branch: lt.branch,
        created_at: work.startedAt || lt.created_at,
        updated_at: work.active ? work.startedAt || lt.created_at : "",
        harness_id: lt.harness_id || "native",
      });
    }
    return extra.length > 0 ? [...base, ...extra] : base;
  }, [swarmParentId, childTasks, allLoadedThreads, live, queued]);

  // When viewing a sub-agent child thread, keep the parent's child task list
  // hydrated so the upper-right vertical switcher always shows Main + siblings.
  useEffect(() => {
    if (swarmParentId && swarmParentId !== selectedThread) {
      void refreshChildTasks(swarmParentId);
    }
  }, [swarmParentId, selectedThread, refreshChildTasks]);

  const sidebarSignals = useMemo<SubagentRuntimeSignals>(
    () => ({
      live,
      childTasks,
      secretReqs,
      userQuestions,
      queued,
      selectedThreadId: selectedThread,
      dismissedFailedIds: dismissedFailedSubagents,
    }),
    [
      live,
      childTasks,
      secretReqs,
      userQuestions,
      queued,
      selectedThread,
      dismissedFailedSubagents,
    ],
  );

  // The working list is live projects only. Archived threads of live
  // projects and archived projects collect in the Archived section, newest
  // first; restoring one moves it back.
  const liveProjects = (projects ?? []).filter((p) => !p.archived_at);
  const archivedProjects = (projects ?? [])
    .filter((p) => Boolean(p.archived_at))
    .sort((a, b) => (b.archived_at ?? "").localeCompare(a.archived_at ?? ""));
  // PR B (Tomte isolation + Scheduled section): shared memos for the sidebar.
  const tomteThreadIds = useMemo(
    () => buildTomteThreadIds(tomtes),
    [tomtes],
  );
  const scheduledThreads = useMemo(
    () => sortScheduledThreadsNewestFirst(collectScheduledThreads(threads)),
    [threads],
  );
  const scheduledProjectLabels = useMemo(() => {
    const out: Record<string, string> = {};
    for (const p of projects ?? []) out[p.id] = projectDisplayName(p);
    return out;
  }, [projects]);
  const scheduledSectionTasks = useMemo(
    () =>
      collectNonTomteScheduledTasks({
        scheduledTasks,
        projectLabels: scheduledProjectLabels,
        tomteThreadIds,
        scheduledThreadIds: new Set(scheduledThreads.map((t) => t.id)),
      }),
    [scheduledTasks, scheduledProjectLabels, tomteThreadIds, scheduledThreads],
  );
  const scheduledSectionCount = scheduledThreads.length + scheduledSectionTasks.length;
  const scheduledSectionCollapsed = isGroupCollapsed(
    scheduledSectionCollapsedPref,
    projectFilter,
  );

  const settled: { project: Project; thread: Thread }[] = [];
  for (const p of liveProjects) {
    for (const t of threads[p.id] ?? []) {
      if (
        t.archived_at &&
        t.kind !== "chat" &&
        t.kind !== "tomte" &&
        t.kind !== "scheduled" &&
        !isTomteSubagent(t, tomteThreadIds) &&
        !t.parent_thread_id &&
        !t.launched_by_thread_id
      ) {
        settled.push({ project: p, thread: t });
      }
    }
  }

  const allModelOptions = useMemo(() => {
    const seen = new Set<string>();
    const out: string[] = [];
    for (const ep of endpoints ?? []) {
      if (ep.archived_at) continue;
      for (const m of ep.models ?? []) {
        const trimmed = m.trim();
        if (trimmed && !seen.has(trimmed)) {
          seen.add(trimmed);
          out.push(trimmed);
        }
      }
    }
    return out;
  }, [endpoints]);

  const defaultModelName = useMemo(() => {
    const projModel = project?.default_model?.trim();
    if (projModel) return projModel;
    return allModelOptions[0] ?? "";
  }, [project, allModelOptions]);

  const activeChat = useMemo(
    () => chats.find((c) => c.id === selectedChatId) ?? null,
    [chats, selectedChatId],
  );

  const liveThreadIds = useMemo(() => {
    const s = new Set<string>();
    for (const [id, st] of Object.entries(live)) {
      if (st.session !== null) s.add(id);
    }
    for (const c of chats) {
      if (isSessionWorking(c.session)) s.add(c.id);
    }
    return s;
  }, [live, chats]);

  const designArtifacts = useMemo(() => {
    const map = new Map<string, VisualArtifact>();
    if (selectedProject) {
      for (const a of projectArtifacts[selectedProject] ?? []) {
        map.set(a.id, a);
      }
    }
    if (selectedThread) {
      for (const a of artifacts[selectedThread] ?? []) {
        map.set(a.id, a);
      }
    }
    return Array.from(map.values());
  }, [projectArtifacts, artifacts, selectedProject, selectedThread]);

  const activeDesignThread = useMemo(
    () =>
      thread ??
      (selectedThread
        ? (allLoadedThreads.find((t) => t.id === selectedThread) ?? null)
        : null),
    [thread, selectedThread, allLoadedThreads],
  );

  const selectDesignArtifact = useCallback(
    (aid: string): void => {
      setDesignArtifactId(aid);
      const art = designArtifacts.find((a) => a.id === aid);
      const targetTid = art?.thread_id?.trim() || "";
      if (targetTid && targetTid !== selectedThread) {
        setSelectedThread(targetTid);
        for (const [pid, list] of Object.entries(threads)) {
          if (list.some((t) => t.id === targetTid)) {
            if (pid !== selectedProject) {
              setSelectedProject(pid);
            }
            break;
          }
        }
        if (mode === "design") {
          window.location.hash = buildModeHash("design", {
            threadId: targetTid,
            artifactId: aid,
          });
        }
      }
    },
    [designArtifacts, selectedThread, threads, selectedProject, mode],
  );

  // QA #12: shared handler so creating a new standalone design thread
  // immediately upserts the created thread into React state alongside
  // selecting it, leaving `activeDesignThread` non-null and ready for
  // feedback submission before refreshThreads settles.
  const handleNewDesignThread = useCallback(() => {
    void (async () => {
      const pid = selectedProjectRef.current ?? projects?.[0]?.id ?? null;
      if (!pid) {
        setBanner("Create or select a project first.");
        return;
      }
      try {
        const th = await api.createThread(pid, "Design session");
        threadTitlesRef.current[th.id] = threadDisplayTitle(th);
        const curList = threadsRef.current[pid] ?? [];
        threadsRef.current = {
          ...threadsRef.current,
          [pid]: [th, ...curList.filter((t) => t.id !== th.id)],
        };
        setThreads((prev) => {
          const list = prev[pid] ?? [];
          const without = list.filter((t) => t.id !== th.id);
          return { ...prev, [pid]: [th, ...without] };
        });
        selectedProjectRef.current = pid;
        selectedThreadRef.current = th.id;
        setSelectedProject(pid);
        setSelectedThread(th.id);
        setDesignArtifactId(null);
        setDesignStageKind("mockup");
        switchMode("design", { threadId: th.id, artifactId: null });
        await refreshThreads(pid);
      } catch (e) {
        fail(e);
      }
    })();
  }, [fail, projects, refreshThreads, switchMode]);

  // Tier 1 update checker: cached status poll plus the flip signal from the
  // Settings → Updates section; the top-bar chip jumps straight to that tab.
  const [updateAvailable, setUpdateAvailable] = useState(false);

  useEffect(() => {
    let cancelled = false;
    const poll = (): void => {
      apiUpdates
        .getStatus()
        .then((st) => {
          if (!cancelled) setUpdateAvailable(st.update_available === true);
        })
        .catch(() => {
          if (!cancelled) setUpdateAvailable(false);
        });
    };
    poll();
    const timer = setInterval(poll, 10 * 60 * 1000);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, []);

  const tomteNeedsCount = useMemo(
    () =>
      tomtes.reduce(
        (acc, t) => acc + (t.pending_holds ?? 0) + (t.pending_questions ?? 0),
        0,
      ),
    [tomtes],
  );

  const projectNeedsCount = useMemo(() => {
    let count = 0;
    for (const t of allLoadedThreads) {
      if (t.archived_at || t.kind === "chat" || t.kind === "tomte") continue;
      const held = live[t.id]?.held === true;
      const qs =
        (t.pending_question_count ?? 0) > 0 ||
        (userQuestions[t.id] ?? []).some((q) => q.status === "pending");
      const secrets = (secretReqs[t.id] ?? []).some(
        (r) => r.status === "pending",
      );
      if (held || qs || secrets) count += 1;
    }
    return count;
  }, [allLoadedThreads, live, userQuestions, secretReqs]);

  const chatNeedsCount = useMemo(() => {
    let count = 0;
    for (const c of chats) {
      if (c.archived_at) continue;
      const heldCount = live[c.id]?.held === true ? 1 : 0;
      const qCount = Math.max(
        c.pending_question_count ?? 0,
        (userQuestions[c.id] ?? []).filter((q) => q.status === "pending")
          .length,
      );
      const secretCount = (secretReqs[c.id] ?? []).some(
        (r) => r.status === "pending",
      )
        ? 1
        : 0;
      count += heldCount + qCount + secretCount;
    }
    return count;
  }, [chats, live, userQuestions, secretReqs]);

  const totalNeedsYou = tomteNeedsCount + projectNeedsCount + chatNeedsCount;

  useEffect(() => {
    window.workbenchDesktop?.setTrayStatus?.({
      needsYouCount: totalNeedsYou,
      mood: totalNeedsYou > 0 ? "needs_you" : "asleep",
    });
  }, [totalNeedsYou]);

  const handleNewChat = async (selection?: {
    endpointId?: string;
    model?: string;
  }): Promise<void> => {
    if (creatingChat) return;
    setCreatingChat(true);
    try {
      const reqBody: CreateChatRequest = {};
      if (selection?.endpointId) {
        reqBody.harness_id = "native";
        reqBody.endpoint_id = selection.endpointId;
        if (selection.model) {
          reqBody.model_override = selection.model;
        }
      } else {
        // Smart first-run default: with no inference endpoints configured, a
        // ready external CLI harness is the honest default for a fresh chat;
        // native (the server default) stays omitted.
        const defaultHarness = pickDefaultHarness(harnesses, endpoints);
        if (defaultHarness !== "native") {
          reqBody.harness_id = defaultHarness;
        }
      }
      const created = await modesApi.createChat(reqBody);
      chatsGenRef.current += 1;
      setChats((prev) => [created, ...prev.filter((c) => c.id !== created.id)]);
      threadTitlesRef.current[created.id] = created.title;
      selectedChatIdRef.current = created.id;
      setSelectedChatId(created.id);
      switchMode("chat", { threadId: created.id });
    } catch (e) {
      fail(e);
    } finally {
      setCreatingChat(false);
    }
  };
  handleNewChatRef.current = handleNewChat;

  const handleArchiveChat = async (cid: string): Promise<void> => {
    await api.archiveThread(cid);
    streamsRef.current.get(cid)?.close();
    streamsRef.current.delete(cid);
    setChats((prev) => {
      const remaining = prev.filter((c) => c.id !== cid);
      setSelectedChatId((cur) =>
        cur === cid ? (remaining[0]?.id ?? null) : cur,
      );
      return remaining;
    });
    await refreshChats({ quiet: true });
  };
  settled.sort((a, b) =>
    (b.thread.archived_at ?? "").localeCompare(a.thread.archived_at ?? ""),
  );
  const settledCount = settled.length + archivedProjects.length;

  const isSettingsRoute =
    hash === "#settings" ||
    hash.startsWith("#settings?") ||
    hash.startsWith("#settings/");
  const wasSettingsRouteRef = useRef(isSettingsRoute);
  useEffect(() => {
    const prev = wasSettingsRouteRef.current;
    wasSettingsRouteRef.current = isSettingsRoute;
    if (prev && !isSettingsRoute) {
      // Refresh harness status, endpoints, and the active thread transcript
      // whenever the operator leaves Settings (including via browser Back), so
      // cleared auth-expired banners, newly-connected endpoints, and
      // newly-signed-in harnesses reflect immediately.
      void loadHarnesses(true);
      void loadEndpoints();
      if (selectedThread) {
        void refreshMessages(selectedThread);
      }
    }
  }, [isSettingsRoute, loadHarnesses, loadEndpoints, refreshMessages, selectedThread]);

  // --- Multi-Stream Autotile hooks (must be before SettingsView early return) ---
  const autotilePanes = useMemo<AutotilePaneData[]>(() => {
    if (!isTiledMode) return [];
    const panes: AutotilePaneData[] = [];
    for (const tid of autotile.tileIds) {
      const th = allLoadedThreads.find((t) => t.id === tid);
      if (th === undefined || th.archived_at) continue;
      const pid = findThreadProject(tid);
      const proj =
        pid !== null
          ? (projects ?? EMPTY_PROJECTS).find((p) => p.id === pid)
          : undefined;
      panes.push({
        thread: th,
        projectName: proj !== undefined ? projectDisplayName(proj) : "",
        msgs: msgs[tid] ?? null,
        pendingQuestionsCount: (userQuestions[tid] ?? EMPTY_QUESTIONS).filter(
          (q) => q.status === "pending",
        ).length,
        pendingSecretsCount: (secretReqs[tid] ?? EMPTY_SECRETS).filter(
          (r) => r.status === "pending",
        ).length,
        hasDraft: loadDraft(`project:${tid}`).trim().length > 0,
        leases: leasesByThread[tid] ?? EMPTY_LEASES,
      });
    }
    return panes;
  }, [
    isTiledMode,
    autotile.tileIds,
    allLoadedThreads,
    findThreadProject,
    projects,
    msgs,
    userQuestions,
    secretReqs,
    leasesByThread,
    // draftRev re-runs the memo on every composer keystroke/send so the
    // focused pane's "draft saved" chip flips live, not on the next unrelated
    // state change.
    draftRev,
  ]);

  const autotileEligibleThreads = useMemo<Thread[]>(() => {
    const out: Thread[] = [];
    for (const p of projects ?? EMPTY_PROJECTS) {
      if (p.archived_at) continue;
      for (const t of threads[p.id] ?? []) {
        if (
          t.archived_at ||
          t.kind === "chat" ||
          t.kind === "tomte" ||
          t.kind === "scheduled" ||
          isSubagentThread(t) ||
          isTomteSubagent(t, tomteThreadIds)
        ) {
          continue;
        }
        out.push(t);
      }
    }
    return out;
  }, [projects, threads, tomteThreadIds]);

  const handleToggleAutotile = useCallback((): void => {
    if (isTiledMode) {
      const exitFocus = autotile.focusedId;
      setAutotile((prev) => exitTiledMode(prev));
      if (exitFocus !== null) {
        const pid = findThreadProject(exitFocus);
        if (pid !== null && pid !== selectedProject) setSelectedProject(pid);
        setSelectedThread(exitFocus);
      }
      return;
    }
    const pair = selectAutotileLaunchPair(
      autotileEligibleThreads,
      selectedThread,
      selectedProject,
    );
    if (pair === null) return;
    const [firstId, secondId] = pair;
    const pid = findThreadProject(firstId);
    if (pid !== null && pid !== selectedProject) setSelectedProject(pid);
    setSelectedThread(firstId);
    setAutotile((prev) =>
      focusTile(enterTiledWithPair(prev, firstId, secondId).state, firstId),
    );
  }, [
    isTiledMode,
    autotile.focusedId,
    autotileEligibleThreads,
    selectedThread,
    selectedProject,
    findThreadProject,
  ]);

  // Per-tile session surfaces: the docked composer's packSkills must match
  // what single-stream ThreadView shows, so each tiled thread's surface is
  // hydrated through the same surfaceCache ThreadView populates.
  const tiledSurfaceKey = isTiledMode ? autotile.tileIds.join(",") : "";
  const [tileSurfaces, setTileSurfaces] = useState<
    Record<string, SessionSurface | null>
  >({});
  useEffect(() => {
    if (tiledSurfaceKey === "") return;
    const ac = new AbortController();
    const { signal } = ac;
    for (const tid of tiledSurfaceKey.split(",")) {
      const cached = surfaceCache.get(tid) as SessionSurface | undefined;
      setTileSurfaces((m) => ({ ...m, [tid]: cached ?? null }));
      api
        .threadSurface(tid, { signal })
        .then((s) => {
          surfaceCache.set(tid, s);
          setTileSurfaces((m) => ({ ...m, [tid]: s }));
        })
        .catch((e: unknown) => {
          if (!signal.aborted && !isAbortError(e)) return;
        });
    }
    return () => {
      ac.abort();
    };
  }, [tiledSurfaceKey]);

  const highlightLaneId =
    (mode === "tomte"
      ? activeTomteRecord?.model || null
      : thread?.model_override || null) ?? null;
  const laneHighlightKey = highlightLaneId
    ? normalizeLaneKey(highlightLaneId)
    : null;
  const handleLaneSelectOccupant = useCallback(
    (occ: LaneOccupant): void => {
      if (occ.tomte_id) {
        const t = tomtes.find((x) => x.id === occ.tomte_id);
        setSelectedTomteId(occ.tomte_id);
        switchModeRef.current("tomte", { tomteId: occ.tomte_id });
        if (t) void refreshTomteDetail(occ.tomte_id);
        return;
      }
      const pid = findThreadProject(occ.thread_id);
      if (pid !== null) setSelectedProject(pid);
      setSelectedThread(occ.thread_id);
      switchModeRef.current("projects", { threadId: occ.thread_id });
    },
    [tomtes, findThreadProject],
  );
  const handleRightRailSelectThread = useCallback(
    (tid: string): void => {
      // Tomtes isolation (PR B): a rail widget that hands us a Tomte thread
      // always routes to Tomtes mode with the Tomte's id — never to a raw
      // Projects thread (the Val Kyrie hijack).
      const linkedTomte = findTomteByThreadIdRef.current(tid);
      if (linkedTomte) {
        setSelectedTomteId(linkedTomte.id);
        switchModeRef.current("tomte", { tomteId: linkedTomte.id });
        return;
      }
      let threadKind: Thread["kind"] | undefined;
      const pid = findThreadProject(tid);
      if (pid !== null) {
        threadKind = (threads[pid] ?? []).find((t) => t.id === tid)?.kind;
        setSelectedProject(pid);
      }
      if (threadKind === "tomte") {
        setMode("tomte");
        saveMode("tomte");
        return;
      }
      setSelectedThread(tid);
      switchModeRef.current("projects", { threadId: tid });
    },
    [findThreadProject, threads],
  );
  const handleRightRailSelectTomte = useCallback((tomteId: string): void => {
    setSelectedTomteId(tomteId);
    switchModeRef.current("tomte", { tomteId });
    void refreshTomteDetailRef.current(tomteId);
  }, []);

  // Defensive guard (PR B): an operator can NEVER be stranded inside an
  // invisible Tomte thread in Projects. If the selected thread resolves to a
  // Tomte (roster match OR kind === "tomte"), redirect to Tomtes mode.
  useEffect(() => {
    if (mode !== "projects" || selectedThread === null) return;
    const linkedTomte = tomtesRef.current.find(
      (x) => x.thread_id === selectedThread,
    );
    if (linkedTomte) {
      setSelectedTomteId(linkedTomte.id);
      switchModeRef.current("tomte", { tomteId: linkedTomte.id });
      return;
    }
    for (const list of Object.values(threadsRef.current)) {
      const t = list.find((x) => x.id === selectedThread);
      if (t?.kind === "tomte") {
        setMode("tomte");
        saveMode("tomte");
        break;
      }
    }
  }, [mode, selectedThread, tomtes]);

  if (isSettingsRoute) {
    const q = hash.includes("?")
      ? new URLSearchParams(hash.slice(hash.indexOf("?") + 1))
      : null;
    const reauthHarness = q?.get("reauth") ?? null;
    const returnThread = q?.get("thread") ?? null;
    const basePart = hash.split("?")[0];
    const tabRaw = basePart.startsWith("#settings/")
      ? basePart.slice("#settings/".length)
      : "";
    const validTabs: readonly SettingsTabId[] = [
      "all",
      "appearance",
      "preferences",
      "harnesses",
      "forge",
      "endpoints",
      "mcp",
      "automations",
      "packs",
      "profiles",
      "telemetry",
      "account",
      "shortcuts",
    ];
    const initialTab = validTabs.includes(tabRaw as SettingsTabId)
      ? (tabRaw as SettingsTabId)
      : reauthHarness
        ? "harnesses"
        : undefined;
    return (
      <>
        <Suspense fallback={<div className="loading-pane">Loading…</div>}>
          <SettingsView
            initialReauthHarness={reauthHarness}
            initialTab={initialTab}
            returnThreadId={returnThread}
            onAuthCompleted={() => {
              void loadHarnesses(true);
              const tid = returnThread ?? selectedThread;
              if (tid) void refreshMessages(tid);
            }}
            onOpenProviderWizard={() => setProviderWizardOpen(true)}
            endpointsRefreshSignal={endpointsRefreshSignal}
            accountSignedIn={accountSignedIn}
            accountAuthMode={setupStatus?.auth_mode}
            onAccountSignedOut={() => void handleAccountSignedOut()}
            setupTailscale={setupStatus?.tailscale}
            onUpdateAvailableChange={setUpdateAvailable}
          />
        </Suspense>
        {providerWizardOpen && (
          <Suspense fallback={null}>
            <FirstRunWizard
              status={setupStatus ?? { needs_setup: false }}
              tailscale={setupStatus?.tailscale}
              initialStep="provider"
              onComplete={() => {
                setProviderWizardOpen(false);
                void loadEndpoints();
                setEndpointsRefreshSignal((n) => n + 1);
              }}
              onStartChat={(selection) => {
                setProviderWizardOpen(false);
                void loadEndpoints();
                setEndpointsRefreshSignal((n) => n + 1);
                void handleNewChat(selection);
              }}
              onSkip={() => setProviderWizardOpen(false)}
              onEndpointsChanged={() => {
                void loadEndpoints();
                setEndpointsRefreshSignal((n) => n + 1);
              }}
              onOpenSettings={(tab) => {
                setProviderWizardOpen(false);
                window.location.hash = `#settings/${tab}`;
              }}
            />
          </Suspense>
        )}
      </>
    );
  }

  // Dock layout (Task 9.6): the rail docks LEFT or RIGHT only (the operator's
  // choice, left default); the activity pane (Task 9.8) docks opposite and is
  // a pull-out, closed by default.

  // --- Lane capacity wiring (Wave 2) ------------------------------------------
  // Highlight lane: the focused thread's model override, or the focused
  // Tomte's model. Lane ids on the wire are normalized lane keys; compare
  // normalized so a raw model string still highlights.
  const railEl = (
    <aside
      className={
        "rail" +
        (railDrawer ? " drawer-open" : "") +
        (railCollapsed ? " collapsed" : "")
      }
      data-rail
      data-rail-dock={railDock}
    >
      {/* Wave 3B: the rail is pure context-list content — brand, mode tabs,
          and the chrome controls moved to the unified top app bar. */}
      {mode === "chat" ? (
        <Suspense fallback={null}>
          <ChatSidebar
            chats={chats}
            selectedChatId={selectedChatId}
            liveThreadIds={liveThreadIds}
            creating={creatingChat}
            onSelectChat={(cid) => setSelectedChatId(cid)}
            onNewChat={() => void handleNewChat()}
            onArchiveChat={(cid) => {
              void handleArchiveChat(cid).catch(fail);
            }}
            onTogglePin={(cid, nextPinned) => {
              void modesApi
                .pinThread(cid, nextPinned)
                .then((updated) => {
                  setChats((prev) =>
                    prev.map((c) =>
                      c.id === cid
                        ? { ...c, ...updated, pinned: nextPinned }
                        : c,
                    ),
                  );
                })
                .catch(fail);
            }}
            onDeleteChat={(cid) => {
              void api
                .deleteThread(cid)
                .then(() => {
                  streamsRef.current.get(cid)?.close();
                  streamsRef.current.delete(cid);
                  setChats((prev) => {
                    const remaining = prev.filter((c) => c.id !== cid);
                    setSelectedChatId((cur) =>
                      cur === cid ? (remaining[0]?.id ?? null) : cur,
                    );
                    return remaining;
                  });
                })
                .catch(fail);
            }}
          />
        </Suspense>
      ) : mode === "design" ? (
        <Suspense fallback={null}>
          <DesignSidebar
            project={project}
            thread={activeDesignThread}
            artifacts={designArtifacts}
            selectedArtifactId={designArtifactId}
            previewStatus={
              activeDesignThread
                ? (previewByThread[activeDesignThread.id] ?? null)
                : null
            }
            stageKind={designStageKind}
            onSelectArtifact={selectDesignArtifact}
            onSelectStageKind={setDesignStageKind}
            onNewMockup={() => {
              mockupSeedCounterRef.current += 1;
              setDesignStageKind("mockup");
              setDesignDraftSeed(
                `Design an interactive mockup (#${mockupSeedCounterRef.current}) for `,
              );
            }}
            onOpenLiveUrl={(url) => {
              if (!activeDesignThread) return;
              void api
                .openPreviewTab(activeDesignThread.id, { url, owner: "human" })
                .then((res) => {
                  setPreviewByThread((m) => ({
                    ...m,
                    [activeDesignThread.id]: res.status,
                  }));
                  setDesignStageKind("live");
                })
                .catch(fail);
            }}
            onBackToProjects={() => switchMode("projects")}
            /* QA #12 (Design polish): one-click fresh design thread from the
               sidebar too, instead of silently inheriting the coding thread. */
            onNewDesignThread={handleNewDesignThread}
          />
        </Suspense>
      ) : mode === "tomte" ? (
        <Suspense fallback={null}>
          <TomteSidebar
            tomtes={tomtes}
            selectedTomteId={selectedTomteId}
            stageIndexById={stageIndexById}
            stageFull={stageFull}
            onSelectTomte={selectTomteFromRail}
            onNewTomte={() => setTomteCreateOpen(true)}
            onStageTomte={stageTomteFromRail}
            onTomteDragStart={(id) => {
              tomteStageDragRef.current = id;
            }}
            onTomteDragEnd={() => {
              setTomteMainDragOver(false);
              queueMicrotask(() => {
                tomteStageDragRef.current = null;
              });
            }}
          />
        </Suspense>
      ) : (
        <>
          <div className="rail-actions">
            <button
              type="button"
              className="new-thread-btn"
              data-new-thread
              title="new thread"
              disabled={projects === null || projects.length === 0}
              onClick={() => setRailForm("thread")}
            >
              <PlusIcon />
              <span>New thread</span>
            </button>
            <button
              type="button"
              className="icon-btn search-btn"
              data-open-palette
              aria-label="jump to a thread"
              title={`jump to a thread (${MOD_KEY}K)`}
              onClick={() => setPaletteOpen(true)}
            >
              <SearchIcon />
            </button>
          </div>

          <div className="label rail-label">
            <span>Projects</span>
            <span className="rail-icons">
              {(isTiledMode || autotileEligibleThreads.length >= 2) && (
                <button
                  type="button"
                  className={
                    "icon-btn autotile-launcher-btn" +
                    (isTiledMode ? " active" : "")
                  }
                  data-autotile-rail-toggle
                  aria-label={
                    isTiledMode
                      ? "Exit autotile grid"
                      : "Tile threads side-by-side"
                  }
                  aria-pressed={isTiledMode}
                  title={
                    isTiledMode
                      ? "Exit autotile grid"
                      : "Tile threads side-by-side (Autotile grid)"
                  }
                  onClick={handleToggleAutotile}
                >
                  <AutotileGridIcon />
                </button>
              )}
              <button
                type="button"
                className="icon-btn"
                data-add-project
                aria-label="add project"
                title="add project"
                disabled={projects === null}
                onClick={() => {
                  setGitChoice(null);
                  setRailForm("project");
                }}
              >
                <FolderPlusIcon />
              </button>
            </span>
          </div>
          <div className="rail-filter-wrap">
            <span className="rail-filter-icon" aria-hidden="true">
              <SearchIcon />
            </span>
            <input
              type="text"
              className="rail-filter-input"
              data-project-filter
              aria-label="Filter projects"
              placeholder="Filter projects…"
              value={projectFilter}
              onChange={(e) => setProjectFilter(e.target.value)}
            />
            {projectFilter && (
              <button
                type="button"
                className="rail-filter-clear"
                data-project-filter-clear
                aria-label="Clear project filter"
                onClick={() => setProjectFilter("")}
              >
                <CloseIcon />
              </button>
            )}
          </div>
          {projects === null ? (
            <div className="meta">loading…</div>
          ) : liveProjects.length === 0 ? (
            <div className="meta">no projects yet</div>
          ) : (() => {
            const grouped = categorizeProjects(
              liveProjects,
              threads,
              live,
              pinnedProjects,
              projectFilter,
              userQuestions,
              secretReqs,
            );
            const totalMatched =
              grouped.pinned.length +
              grouped.active.length +
              grouped.all.length;
            if (totalMatched === 0 && scheduledSectionCount === 0) {
              return (
                <div className="meta" style={{ padding: "4px 6px" }}>
                  No matching projects{" "}
                  <button
                    type="button"
                    className="btn-mini"
                    onClick={() => setProjectFilter("")}
                  >
                    Clear
                  </button>
                </div>
              );
            }

            const renderProjectRow = (p: Project) => {
              const isSel = p.id === selectedProject;
              const isPinned = pinnedProjects.has(p.id);
              const all = threads[p.id] ?? [];
              // PR B: scheduled-run threads live in the dedicated Scheduled
              // section, and Tomte subagents (parent/launcher is a Tomte
              // thread) stay inside Tomtes — neither clutters Projects.
              const projectAll = all.filter(
                (t) =>
                  t.kind !== "chat" &&
                  t.kind !== "tomte" &&
                  t.kind !== "scheduled" &&
                  !isTomteSubagent(t, tomteThreadIds),
              );
              const counts = projectActivityCounts(
                projectAll,
                live,
                userQuestions,
                secretReqs,
              );
              const isCollapsed = collapsedProjects.has(p.id);
              const isExpanded =
                !isCollapsed && (isSel || expandedProjects.has(p.id));
              const shownNodes = buildProjectSidebarTree(
                projectAll,
                isExpanded,
                sidebarSignals,
              );
              const showThreadList =
                !isCollapsed && (isExpanded || shownNodes.length > 0);

              const toggleProjectExpand = (): void => {
                if (isSel) {
                  setCollapsedProjects((prev) => {
                    const next = new Set(prev);
                    if (next.has(p.id)) next.delete(p.id);
                    else next.add(p.id);
                    return next;
                  });
                } else {
                  setCollapsedProjects((prev) => {
                    if (!prev.has(p.id)) return prev;
                    const next = new Set(prev);
                    next.delete(p.id);
                    return next;
                  });
                  setSelectedProject(p.id);
                }
              };

              const renderSidebarNode = (node: SidebarTreeNode) => {
                const t = node.thread;
                const isTopLevelRoot = node.depth === 0 && !node.isSubagent;
                const hasVisibleChildren = node.children.length > 0;
                const rowSelected =
                  t.id === selectedThread ||
                  (isTopLevelRoot && node.selectedInSubtree);
                const rowHeld =
                  isTopLevelRoot && !hasVisibleChildren
                    ? node.anyHeld
                    : node.held;
                const rowSecret =
                  isTopLevelRoot && !hasVisibleChildren
                    ? node.anySecret
                    : node.secretPending;
                const rowQuestion =
                  isTopLevelRoot && !hasVisibleChildren
                    ? node.anyQuestion
                    : node.questionPending;
                return (
                  <div
                    key={t.id}
                    className={
                      node.depth === 0 ? "thread-cluster" : "subagent-cluster"
                    }
                  >
                    <ThreadRow
                      thread={t}
                      selected={rowSelected}
                      liveSession={workingSession(live, t)}
                      liveSubCount={
                        isTopLevelRoot ? node.activeDescendantCount : 0
                      }
                      held={rowHeld}
                      secretPending={rowSecret}
                      questionPending={rowQuestion}
                      child={node.isSubagent}
                      subagentDepth={node.depth}
                      subagentStatus={node.isSubagent ? node.status : undefined}
                      lanePill={node.isSubagent ? node.lanePill : null}
                      autotileSlot={
                        mode === "projects" &&
                        !node.isSubagent &&
                        !t.archived_at
                          ? autotile.tileIds.indexOf(t.id) >= 0
                            ? autotile.tileIds.indexOf(t.id) + 1
                            : null
                          : undefined
                      }
                      autotileAddHidden={
                        mode === "projects" &&
                        !node.isSubagent &&
                        !t.archived_at &&
                        autotile.tileIds.length >= MAX_AUTOTILE_PANES
                      }
                      onAutotileDragStart={
                        mode === "projects" &&
                        !node.isSubagent &&
                        !t.archived_at
                          ? onThreadDragStart
                          : undefined
                      }
                      onAutotileDragEnd={onThreadDragEnd}
                      onAutotileFocus={
                        mode === "projects" &&
                        !node.isSubagent &&
                        !t.archived_at
                          ? focusExistingTile
                          : undefined
                      }
                      onAutotileAdd={
                        mode === "projects" &&
                        !node.isSubagent &&
                        !t.archived_at
                          ? handleAddTile
                          : undefined
                      }
                      onSelect={() => jumpToThread(t.id)}
                      onDismiss={
                        node.isSubagent && node.status === "failed"
                          ? () => dismissFailedSubagent(t.id)
                          : undefined
                      }
                      onArchive={() => void archiveThread(p.id, t.id)}
                      onDelete={() => void deleteThread(p.id, t.id)}
                    />
                    {hasVisibleChildren && (
                      <div
                        className="subagent-children"
                        data-subagent-children={t.id}
                      >
                        {node.children.map((kid) => renderSidebarNode(kid))}
                      </div>
                    )}
                  </div>
                );
              };

              return (
                <div
                  key={p.id}
                  className={
                    "node-wrap" +
                    (dragProject !== null &&
                    dragProject !== p.id &&
                    dragOver === p.id
                      ? " drop-target"
                      : "")
                  }
                  data-node-wrap={p.id}
                  onDragEnter={(ev) => {
                    if (dragOnProjectRow(ev)) ev.preventDefault();
                  }}
                  onDragOver={(ev) => {
                    if (dragOnProjectRow(ev)) onProjectDragOver(ev, p.id);
                  }}
                  onDrop={(ev) => {
                    if (dragOnProjectRow(ev)) onProjectDrop(ev, p.id);
                  }}
                >
                  <div
                    className={
                      "node" +
                      (isSel ? " selected" : "") +
                      (dragProject === p.id ? " dragging" : "")
                    }
                    draggable
                    data-project-row={p.id}
                    aria-label={`select project ${projectDisplayName(p)}`}
                    onClick={(ev) => {
                      if (
                        ev.target instanceof Element &&
                        ev.target.closest("[data-no-drag]")
                      ) {
                        return;
                      }
                      toggleProjectExpand();
                    }}
                    onKeyDown={(ev) => {
                      if (ev.target !== ev.currentTarget) return;
                      if (ev.key === "Enter" || ev.key === " ") {
                        ev.preventDefault();
                        toggleProjectExpand();
                      }
                    }}
                    tabIndex={0}
                    onDragStart={(ev) => {
                      if (
                        ev.target instanceof Element &&
                        ev.target.closest("[data-no-drag]")
                      ) {
                        ev.preventDefault();
                        return;
                      }
                      onProjectDragStart(ev, p.id);
                    }}
                    onDragEnd={onProjectDragEnd}
                  >
                    <span
                      className="drag-handle"
                      data-drag-handle={p.id}
                      title="drag to reorder"
                      aria-hidden
                    >
                      ⠿
                    </span>
                    <span
                      className={"node-chev" + (showThreadList ? " open" : "")}
                      aria-hidden
                    >
                      <ChevronIcon />
                    </span>
                    <span className="grow">
                      <span
                        className="project-name"
                        title={
                          p.git_remote_url
                            ? `${p.path} (${p.git_remote_url})`
                            : p.path
                        }
                      >
                        {projectDisplayName(p)}
                      </span>
                    </span>
                    {isPinned && (
                      <span className="node-pin-badge" title="Pinned project">
                        <ProjectStarIcon filled />
                      </span>
                    )}
                    {counts.activeCount > 0 && (
                      <span
                        className={
                          "node-active-pill" +
                          (counts.attentionCount > 0 ? " is-warn" : "")
                        }
                        title={`${counts.activeCount} active`}
                      >
                        {counts.activeCount}
                      </span>
                    )}
                    {counts.rootCount > 0 && (
                      <span
                        className="node-count"
                        aria-label={`${counts.rootCount} threads`}
                      >
                        {counts.rootCount}
                      </span>
                    )}
                    <span className="row-actions" data-no-drag>
                      <RowAction
                        label={isPinned ? "Unpin project" : "Pin project"}
                        icon={<ProjectStarIcon filled={isPinned} />}
                        attrs={{ "data-pin-project": p.id }}
                        onClick={() => togglePinProject(p.id)}
                      />
                      <RowAction
                        label="New thread"
                        icon={<PlusIcon />}
                        attrs={{ "data-project-new-thread": p.id }}
                        onClick={() => {
                          setSelectedProject(p.id);
                          setRailForm("thread");
                        }}
                      />
                      <RowAction
                        label="Project settings"
                        icon={<GearIcon />}
                        attrs={{ "data-project-settings": p.id }}
                        onClick={() => setProjectSettingsId(p.id)}
                      />
                      <RowAction
                        label="Archive"
                        icon={<ArchiveIcon />}
                        attrs={{ "data-archive-project": p.id }}
                        onClick={() => void archiveProject(p.id)}
                      />
                    </span>
                  </div>
                  {showThreadList && (
                    <div className="threads">
                      {shownNodes.length === 0 && isExpanded && (
                        <div className="meta" style={{ padding: "2px 6px" }}>
                          no threads
                        </div>
                      )}
                      {shownNodes.map((node) => renderSidebarNode(node))}
                    </div>
                  )}
                </div>
              );
            };

            const renderGroup = (
              groupId: SidebarGroupId,
              label: string,
              list: Project[],
            ) => {
              if (list.length === 0) return null;
              // PR B: every group (pinned / active / all) collapses with the
              // same chevron + count toggle; an active filter auto-expands.
              const groupCollapsed = isGroupCollapsed(
                groupId === "pinned"
                  ? pinnedProjectsCollapsed
                  : groupId === "active"
                    ? activeProjectsCollapsed
                    : allProjectsCollapsed,
                projectFilter,
              );
              const toggleGroup = (): void => {
                if (groupId === "pinned") {
                  setPinnedProjectsCollapsed((prev) => !prev);
                } else if (groupId === "active") {
                  setActiveProjectsCollapsed((prev) => !prev);
                } else {
                  setAllProjectsCollapsed((prev) => !prev);
                }
              };
              return (
                <div
                  key={groupId}
                  className="rail-proj-group"
                  data-project-group={groupId}
                  data-project-group-collapsed={
                    groupCollapsed ? "true" : "false"
                  }
                >
                  <button
                    type="button"
                    className="rail-proj-group-label rail-proj-group-toggle"
                    data-project-group-toggle={groupId}
                    aria-expanded={!groupCollapsed}
                    onClick={toggleGroup}
                  >
                    <span className="rail-proj-group-toggle-left">
                      <span
                        className={
                          "node-chev" + (!groupCollapsed ? " open" : "")
                        }
                        aria-hidden
                      >
                        <ChevronIcon />
                      </span>
                      <span>{label}</span>
                    </span>
                    <span>{list.length}</span>
                  </button>
                  {!groupCollapsed && list.map((p) => renderProjectRow(p))}
                </div>
              );
            };

            const renderScheduledSection = () => {
              if (scheduledSectionCount === 0) return null;
              // A project filter never hides the scheduled rows: they are
              // scheduled-run threads/tasks, not projects (same rule that
              // auto-expands the groups below).
              return (
                <div
                  className="rail-proj-group"
                  data-project-group="scheduled"
                  data-project-group-collapsed={
                    scheduledSectionCollapsed ? "true" : "false"
                  }
                >
                  <button
                    type="button"
                    className="rail-proj-group-label rail-proj-group-toggle"
                    data-project-group-toggle="scheduled"
                    aria-expanded={!scheduledSectionCollapsed}
                    onClick={() =>
                      setScheduledSectionCollapsed((prev) => !prev)
                    }
                  >
                    <span className="rail-proj-group-toggle-left">
                      <span
                        className={
                          "node-chev" + (!scheduledSectionCollapsed ? " open" : "")
                        }
                        aria-hidden
                      >
                        <ChevronIcon />
                      </span>
                      <span>Scheduled</span>
                    </span>
                    <span>{scheduledSectionCount}</span>
                  </button>
                  {!scheduledSectionCollapsed && (
                    <>
                      {scheduledThreads.map((t) => {
                        const pid = findThreadProject(t.id);
                        const isSel = t.id === selectedThread;
                        const liveSt = live[t.id];
                        const working = isThreadWorking(live, t);
                        const status = working
                          ? "working"
                          : liveSt?.held
                            ? "held"
                            : (t.last_session_status ?? "idle");
                        // Match the rail's .thread-row treatment exactly: the
                        // same gutter .dot, borderless row, and quiet meta.
                        const dotClass = working
                          ? "dot dot-live"
                          : liveSt?.held
                            ? "dot dot-held"
                            : status === "working"
                              ? "dot dot-good"
                              : status === "failed"
                                ? "dot dot-crit"
                                : "dot dot-idle";
                        const projectLabel = pid
                          ? projectDisplayName(
                              projects.find((x) => x.id === pid) ??
                                ({ id: pid } as Project),
                            )
                          : undefined;
                        return (
                          <ScheduledThreadRow
                            key={t.id}
                            thread={t}
                            selected={isSel}
                            dotClass={dotClass}
                            status={status}
                            projectLabel={projectLabel}
                            onSelect={() => handleRightRailSelectThread(t.id)}
                            onArchive={
                              pid ? () => void archiveThread(pid, t.id) : undefined
                            }
                            onDelete={
                              pid ? () => void deleteThread(pid, t.id) : undefined
                            }
                          />
                        );
                      })}
                      {scheduledSectionTasks
                        .filter((e) => !e.hasThreadRow)
                        .map((e) => {
                          const activate = (): void => {
                            const bound = e.task.bound_thread_id?.trim();
                            const isLiveProject = liveProjects.some(
                              (p) => p.id === e.task.project_id,
                            );
                            if (
                              bound &&
                              bound.startsWith("tomte_") &&
                              tomtes.some((tm) =>
                                (tm.project_ids ?? []).includes(
                                  e.task.project_id,
                                ),
                              )
                            ) {
                              // Bound to a Tomte: route to Tomtes mode.
                              const linked = tomtes.find((tm) =>
                                (tm.project_ids ?? []).includes(
                                  e.task.project_id,
                                ),
                              );
                              if (linked) {
                                setSelectedTomteId(linked.id);
                                switchMode("tomte", { tomteId: linked.id });
                                return;
                              }
                            }
                            // Only follow the bound thread when the task
                            // actively binds to it (bind_to_current_thread);
                            // a stale bound_thread_id must not yank the user
                            // into an old project thread.
                            if (
                              bound &&
                              e.task.bind_to_current_thread === true
                            ) {
                              handleRightRailSelectThread(bound);
                              return;
                            }
                            if (isLiveProject) {
                              // Otherwise open the project's Schedules view.
                              setSelectedProject(e.task.project_id);
                              switchMode("projects", {});
                              void refreshScheduledTasks(e.task.project_id);
                              setSchedulesPanelRequest({
                                projectId: e.task.project_id,
                                nonce: Date.now(),
                              });
                            }
                          };
                          return (
                            <ScheduledTaskRow
                              key={e.task.id}
                              task={e.task}
                              projectLabel={e.projectLabel}
                              summary={scheduledTaskSummary(e.task)}
                              onSelect={activate}
                              onDelete={() =>
                                void deleteScheduledTaskRow(
                                  e.task.id,
                                  e.task.project_id,
                                )
                              }
                            />
                          );
                        })}
                    </>
                  )}
                </div>
              );
            };

            return (
              <>
                {renderGroup("pinned", "Pinned", grouped.pinned)}
                {renderGroup("active", "Active", grouped.active)}
                {renderScheduledSection()}
                {renderGroup("all", "All Projects", grouped.all)}
              </>
            );
          })()}
          {settledCount > 0 && (
            <div
              className="settled"
              data-settled
              data-settled-open={settledOpen ? "true" : "false"}
            >
              <button
                type="button"
                className="settled-toggle"
                data-settled-toggle
                aria-expanded={settledOpen}
                onClick={() => setSettledOpen((o) => !o)}
              >
                <span
                  className={"node-chev" + (settledOpen ? " open" : "")}
                  aria-hidden
                >
                  <ChevronIcon />
                </span>
                Archived
                <span className="meta">{settledCount}</span>
              </button>
              {settledOpen && (
                <div className="settled-list">
                  {settled.map(({ project: sp, thread: st }) => (
                    <ThreadRow
                      key={st.id}
                      thread={st}
                      archived
                      note={`${projectDisplayName(sp)} · ${relativeAge(st.archived_at ?? "")}`}
                      rowAttrs={{ "data-settled-row": st.id }}
                      selected={st.id === selectedThread}
                      held={false}
                      liveSession={null}
                      onSelect={() => {
                        setSelectedProject(sp.id);
                        setSelectedThread(st.id);
                      }}
                      onRestore={() => void unarchiveThread(sp.id, st.id)}
                      onDelete={() => void deleteThread(sp.id, st.id)}
                    />
                  ))}
                  {archivedProjects.map((ap) => {
                    const open = openArchived.includes(ap.id);
                    const apThreads = (threads[ap.id] ?? []).filter(
                      (t) => t.kind !== "chat" && t.kind !== "tomte",
                    );
                    return (
                      <div
                        key={ap.id}
                        className="settled-project"
                        data-settled-project={ap.id}
                      >
                        <div
                          className="node settled-node"
                          role="button"
                          tabIndex={0}
                          aria-expanded={open}
                          title={ap.path}
                          onClick={() =>
                            setOpenArchived((o) =>
                              o.includes(ap.id)
                                ? o.filter((x) => x !== ap.id)
                                : [...o, ap.id],
                            )
                          }
                          onKeyDown={(ev) => {
                            if (ev.target !== ev.currentTarget) return;
                            if (ev.key === "Enter" || ev.key === " ") {
                              ev.preventDefault();
                              setOpenArchived((o) =>
                                o.includes(ap.id)
                                  ? o.filter((x) => x !== ap.id)
                                  : [...o, ap.id],
                              );
                            }
                          }}
                        >
                          <span
                            className={"node-chev" + (open ? " open" : "")}
                            aria-hidden
                          >
                            <ChevronIcon />
                          </span>
                          <span className="grow">
                            <span className="project-name">
                              {projectDisplayName(ap)}
                            </span>
                          </span>
                          <span className="node-count">
                            {relativeAge(ap.archived_at ?? "")}
                          </span>
                          <span className="row-actions" data-no-drag>
                            <RowAction
                              label="Project settings"
                              icon={<GearIcon />}
                              attrs={{ "data-project-settings": ap.id }}
                              onClick={() => setProjectSettingsId(ap.id)}
                            />
                            <RowAction
                              label="Restore"
                              icon={<RestoreIcon />}
                              attrs={{ "data-restore-project": ap.id }}
                              onClick={() => void unarchiveProject(ap.id)}
                            />
                          </span>
                        </div>
                        {open && (
                          <div className="threads">
                            {apThreads.length === 0 && (
                              <div className="meta">no threads</div>
                            )}
                            {apThreads.map((t) => (
                              <ThreadRow
                                key={t.id}
                                thread={t}
                                archived
                                rowAttrs={{ "data-settled-row": t.id }}
                                selected={t.id === selectedThread}
                                held={false}
                                liveSession={null}
                                onSelect={() => {
                                  setSelectedProject(ap.id);
                                  setSelectedThread(t.id);
                                }}
                                onDelete={() => void deleteThread(ap.id, t.id)}
                              />
                            ))}
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              )}
            </div>
          )}
        </>
      )}
    </aside>
  );

  const handleSignedIn = async (user?: {
    username?: string;
    role?: string;
  }): Promise<void> => {
    setSignedOut(false);
    setBanner(null);
    if (user?.username || user?.role) {
      setProfileUser(user);
    }
    await api
      .setupStatus()
      .then((st) => {
        if (st) setSetupStatus(st);
      })
      .catch(() => undefined);
    await refreshAll();
    await loadEndpoints();
    if (mode === "chat") {
      await refreshChats({ quiet: true });
    }
    await refreshTomtes({ quiet: true });
  };

  const submitSignIn = (ev: FormEvent): void => {
    ev.preventDefault();
    const token = signInToken;
    setSignInBusy(true);
    setSignInToken("");
    void (async () => {
      try {
        await api.signIn(token);
        await handleSignedIn();
      } catch (e) {
        setSignedOut(true);
        setBanner(e instanceof Error ? e.message : String(e));
      } finally {
        setSignInBusy(false);
      }
    })();
  };

  // --- Multi-Stream Autotile cockpit render ---------------------------------
  const autotileGridEl = isTiledMode ? (
    <Suspense fallback={<div className="loading-pane">Loading…</div>}>
      <AutotileGrid
      panes={autotilePanes}
      focusedId={autotile.focusedId}
      zoomedId={autotile.zoomedId}
      gridClass={
        computeGridLayout(autotilePanes.length, autotile.zoomedId !== null)
          .className
      }
      maxTiles={MAX_AUTOTILE_PANES}
      autoFocus={autotile.autoFocus}
      flashTileId={flashTileId}
      onFocus={(tid) => {
        setAutotile((prev) => focusTile(prev, tid));
        setSelectedThread(tid);
      }}
      onRemove={(tid) => {
        const next = removeTile(autotile, tid);
        setAutotile(next);
        // 2 → 1 leaves exactly one tile: that is single-stream again, so
        // normalize the state (no stray 1-element tileIds with a phantom #1
        // badge) and move the selection to the surviving focused thread.
        if (next.tileIds.length < 2 && next.focusedId !== null) {
          const normalized = exitTiledMode(next);
          setAutotile(normalized);
          const pid = findThreadProject(next.focusedId);
          if (pid !== null && pid !== selectedProject) setSelectedProject(pid);
          setSelectedThread(next.focusedId);
        }
      }}
      onToggleZoom={(tid) => {
        setAutotile((prev) => toggleZoomTile(prev, tid));
      }}
      onToggleAutoFocus={() => {
        setAutotile((prev) => setAutoFocus(prev, !prev.autoFocus));
      }}
      onExitGrid={() => {
        const exitFocus = autotile.focusedId;
        setAutotile((prev) => exitTiledMode(prev));
        if (exitFocus !== null) {
          const pid = findThreadProject(exitFocus);
          if (pid !== null && pid !== selectedProject) setSelectedProject(pid);
          setSelectedThread(exitFocus);
        }
      }}
      onDropThread={(tid) => {
        handleMainDropThread(tid);
      }}
      onDecideHeld={async (threadId, decisionId, body) =>
        decideHeld(threadId, decisionId, {
          verdict: body.verdict,
          ...(body.reason !== undefined ? { reason: body.reason } : {}),
          ...(body.modified_args !== undefined
            ? { modified_args: body.modified_args }
            : {}),
          ...(body.grant !== undefined ? { grant: body.grant } : {}),
        })
      }
      onRevokeLease={(tid, lid) => revokeLease(tid, lid)}
      onStopSession={(sid) => void stopSession(sid)}
      onReviewChanges={(tid, filePath) => {
        setAutotile((prev) => exitTiledMode(prev));
        const pid = findThreadProject(tid);
        if (pid !== null && pid !== selectedProject) setSelectedProject(pid);
        setSelectedThread(tid);
        gitReviewNonceRef.current += 1;
        setGitReviewRequest({
          threadId: tid,
          file: filePath?.trim() || undefined,
          nonce: gitReviewNonceRef.current,
        });
      }}
      composer={
        isTiledMode && thread !== null && project !== null ? (
          <Composer
            key={thread.id}
            thread={thread}
            project={project}
            endpoints={endpoints}
            harnesses={harnesses}
            harnessLocked={(msgs[thread.id]?.turns.length ?? 0) > 0}
            running={
              liveState?.session !== null && liveState?.session !== undefined
            }
            queued={queued[thread.id] ?? EMPTY_QUEUED}
            packSkills={tileSurfaces[thread.id]?.pack_skills ?? EMPTY_PACK_SKILLS}
            onEditQueue={(qid, text) => editQueueItem(thread.id, qid, text)}
            onCancelQueue={(qid) => cancelQueueItem(thread.id, qid)}
            onReorderQueue={(ids) => reorderQueue(thread.id, ids)}
            onPromoteQueue={(qid) => promoteQueueItem(thread.id, qid)}
            onSend={(text, atts, sendMode) =>
              sendMessage(thread.id, text, atts, sendMode)
            }
            onPatch={(body) => void patchThreadSelectors(thread.id, body)}
            onRefreshProbe={(id) => void refreshEndpointProbe(id)}
            onConnect={(name, url, key) =>
              connectEndpoint(thread.id, name, url, key)
            }
            onError={fail}
            onStop={() => {
              const sid = liveState?.session?.id;
              if (sid !== undefined) void stopSession(sid);
            }}
            voiceAutoSpeak={chatAutoSpeak}
            onToggleVoiceAutoSpeak={toggleChatAutoSpeak}
            voiceSummarize={chatVoiceSummarize}
            onToggleVoiceSummarize={toggleChatVoiceSummarize}
            voiceSpeaking={chatSpeaking}
            onStopVoiceSpeaking={stopChatSpeaking}
            voice={chatVoice || undefined}
            voices={chatVoiceOptions}
            onChangeVoice={handleChangeChatVoice}
            insertRequest={insertForThread(thread.id)}
            onConsumeInsert={handleConsumeComposerInsert}
          />
        ) : null
      }
      />
    </Suspense>
  ) : null;

  const viewEl = (
    <main
      className="view"
      data-view
      onDragOver={
        mode === "projects"
          ? onMainDragOver
          : mode === "tomte" && !isTomteTiledMode
            ? onMainTomteDragOver
            : undefined
      }
      onDragLeave={
        mode === "projects"
          ? onMainDragLeave
          : mode === "tomte" && !isTomteTiledMode
            ? onMainTomteDragLeave
            : undefined
      }
      onDrop={
        mode === "projects"
          ? onMainDrop
          : mode === "tomte" && !isTomteTiledMode
            ? onMainTomteDrop
            : undefined
      }
    >
      {/* The main drop overlay belongs to SINGLE-STREAM Projects mode: in
          tiled mode AutotileGrid renders its own in-grid drop overlay, so a
          second banner here would be noise on top of noise. */}
      {!isTiledMode && mode === "projects" && (
        <div
          className={
            "autotile-main-drop" + (autotileMainDragOver ? " is-over" : "")
          }
          data-autotile-main-drop={autotileMainDragOver ? "true" : "false"}
        >
          Release to tile this thread alongside the focused stream
        </div>
      )}
      {/* Tomtes single-stream parity: dragging a rail Tomte over <main>
          lights up the same clean drop banner. */}
      {mode === "tomte" && !isTomteTiledMode && (
        <div
          className={
            "autotile-main-drop" + (tomteMainDragOver ? " is-over" : "")
          }
          data-tomte-main-drop={tomteMainDragOver ? "true" : "false"}
        >
          Release to tile this Tomte alongside{" "}
          {tomtes.find((t) => t.id === selectedTomteId)?.name ??
            "the focused Tomte"}
        </div>
      )}
      {(setupStatus?.needs_setup === true && !wizardDismissed) ||
      providerWizardOpen ? (
        <Suspense fallback={<div className="loading-pane">Loading…</div>}>
          <FirstRunWizard
            status={setupStatus ?? { needs_setup: false }}
            tailscale={setupStatus?.tailscale}
            initialStep={providerWizardOpen ? "provider" : "account"}
            onAccountCreated={(user) => {
              wizardAccountCreatedRef.current = true;
              if (user.username || user.role) {
                setProfileUser(user);
              }
              setSetupStatus((prev) => ({
                ...(prev ?? { needs_setup: true }),
                multi_user_enabled: true,
                auth_mode: "multi_user",
              }));
            }}
            onComplete={() => {
              if (providerWizardOpen) {
                setProviderWizardOpen(false);
                void loadEndpoints();
                void loadHarnesses(true);
                setEndpointsRefreshSignal((n) => n + 1);
                return;
              }
              const created = wizardAccountCreatedRef.current;
              wizardAccountCreatedRef.current = false;
              if (created) {
                setSetupStatus((prev) => ({
                  ...(prev ?? { needs_setup: false }),
                  needs_setup: false,
                  multi_user_enabled: true,
                  auth_mode:
                    prev?.auth_mode && prev.auth_mode !== "loopback"
                      ? prev.auth_mode
                      : "multi_user",
                }));
              } else {
                setSetupStatus((prev) =>
                  prev
                    ? { ...prev, needs_setup: false }
                    : { needs_setup: false },
                );
              }
              setWizardDismissed(false);
              setSignedOut(false);
              setBanner(null);
              void (async () => {
                await api
                  .setupStatus()
                  .then((st) => {
                    if (st) setSetupStatus(st);
                  })
                  .catch(() => undefined);
                await refreshAll();
                await loadEndpoints();
                await loadHarnesses(true);
                if (mode === "chat") {
                  await refreshChats({ quiet: true });
                }
                await refreshTomtes({ quiet: true });
              })();
            }}
            onSkip={() => {
              if (providerWizardOpen) {
                setProviderWizardOpen(false);
              } else {
                setWizardDismissed(true);
              }
            }}
            onStartChat={(selection) => {
              setProviderWizardOpen(false);
              void loadEndpoints();
              void loadHarnesses(true);
              setEndpointsRefreshSignal((n) => n + 1);
              void handleNewChat(selection);
            }}
            onEndpointsChanged={() => {
              void loadEndpoints();
              setEndpointsRefreshSignal((n) => n + 1);
            }}
            onOpenSettings={(tab) => {
              setProviderWizardOpen(false);
              window.location.hash = `#settings/${tab}`;
            }}
          />
        </Suspense>
      ) : signedOut ? (
        <SignInView
          setupStatus={setupStatus}
          banner={banner}
          signInToken={signInToken}
          onChangeSignInToken={setSignInToken}
          signInBusy={signInBusy}
          onSubmitToken={submitSignIn}
          onSignedIn={handleSignedIn}
        />
      ) : (
        <>
          {serverUpdateCommit !== null && (
            <div
              className="banner banner-server-update"
              role="status"
              data-server-update-banner
            >
              <span className="banner-text">
                Workbench updated — reload to load the latest UI
                <span className="meta">
                  {serverUpdateCommit.slice(0, 7)}
                </span>
              </span>
              <button
                type="button"
                className="btn btn-primary"
                data-server-update-reload
                onClick={() => window.location.reload()}
              >
                Reload
              </button>
              <button
                type="button"
                className="banner-x"
                aria-label="dismiss server update banner"
                data-server-update-dismiss
                onClick={() => setServerUpdateCommit(null)}
              >
                <CloseIcon />
              </button>
            </div>
          )}
          {banner !== null && (
            <div className="banner" role="alert">
              <span className="banner-text">{banner}</span>
              <button
                type="button"
                className="banner-x"
                aria-label="dismiss"
                onClick={() => setBanner(null)}
              >
                <CloseIcon />
              </button>
            </div>
          )}
          {mode === "chat" ? (
            <ErrorBoundary
              scope="chat workspace"
              resetKey={activeChat?.id ?? "none"}
            >
              <Suspense fallback={<div className="loading-pane">Loading…</div>}>
                <ChatWorkspace
                  chat={activeChat}
                  chats={chats}
                  onOpenRail={() => setRailDrawer(true)}
                  voiceAutoSpeak={chatAutoSpeak}
                  onToggleAutoSpeak={toggleChatAutoSpeak}
                  voiceSummarize={chatVoiceSummarize}
                  onToggleVoiceSummarize={toggleChatVoiceSummarize}
                  voiceSpeaking={chatSpeaking}
                  onStopSpeaking={stopChatSpeaking}
                  voice={chatVoice || undefined}
                  voices={chatVoiceOptions}
                  onChangeVoice={handleChangeChatVoice}
                  onError={fail}
                  projects={liveProjects}
                  messages={
                    activeChat
                      ? (msgs[activeChat.id]?.messages ?? EMPTY_MESSAGES)
                      : EMPTY_MESSAGES
                  }
                  artifacts={
                    activeChat
                      ? (artifacts[activeChat.id] ?? EMPTY_ARTIFACTS)
                      : EMPTY_ARTIFACTS
                  }
                  harnesses={harnesses ?? EMPTY_HARNESSES}
                  endpoints={endpoints ?? EMPTY_ENDPOINTS}
                  models={allModelOptions}
                  defaultModel={defaultModelName}
                  onNewChat={() => void handleNewChat()}
                  onArchiveChat={
                    activeChat
                      ? () => handleArchiveChat(activeChat.id)
                      : undefined
                  }
                  onSend={async (text, attachmentIds, sendMode, voiceCall) => {
                    if (!activeChat) return;
                    try {
                      await api.postMessage(
                        activeChat.id,
                        text,
                        attachmentIds,
                        sendMode,
                        voiceCall,
                      );
                      await refreshMessages(activeChat.id);
                      if (
                        !activeChat.title ||
                        activeChat.title === "New chat" ||
                        activeChat.title === `thread ${activeChat.id}`
                      ) {
                        void refreshChats({ quiet: true });
                      }
                    } catch (e) {
                      if (e instanceof ApiError && e.code === "unauthorized")
                        fail(e);
                      throw e;
                    }
                  }}
                  onStop={async () => {
                    if (!activeChat) return;
                    const sid =
                      live[activeChat.id]?.session?.id ??
                      activeChat.session?.id;
                    if (sid) {
                      await stopSession(sid);
                    }
                  }}
                  onFork={async (atMessageId) => {
                    if (!activeChat) return;
                    const res = await api.forkThread(
                      activeChat.id,
                      atMessageId ? { up_to_message_id: atMessageId } : {},
                    );
                    await refreshChats({ quiet: true });
                    setSelectedChatId(res.thread.id);
                  }}
                  onUpdateChatConfig={async (patch) => {
                    if (!activeChat) return;
                    const updated = await api.patchThread(activeChat.id, patch);
                    setChats((prev) =>
                      prev.map((c) =>
                        c.id === activeChat.id ? { ...c, ...updated } : c,
                      ),
                    );
                    threadTitlesRef.current[updated.id] = updated.title;
                  }}
                  onPromote={async (req) => {
                    if (!activeChat) throw new Error("No active chat selected");
                    const resp = await modesApi.promoteThread(
                      activeChat.id,
                      req,
                    );
                    await refreshAll();
                    return resp;
                  }}
                  onOpenPromoted={(resp, targetMode) => {
                    void (async () => {
                      pinnedThreadSelectionRef.current = {
                        projectId: resp.target_project_id,
                        threadId: resp.target_thread_id,
                      };
                      await refreshAll();
                      setSelectedProject(resp.target_project_id);
                      setSelectedThread(resp.target_thread_id);
                      // Explicit threadId: never let switchMode's fallback
                      // write the pre-navigation thread into the hash.
                      switchMode(targetMode, {
                        threadId: resp.target_thread_id,
                      });
                    })();
                  }}
                />
              </Suspense>
            </ErrorBoundary>
          ) : mode === "design" ? (
            <ErrorBoundary
              scope="design studio"
              resetKey={`${selectedProject ?? "none"}:${activeDesignThread?.id ?? "none"}`}
            >
              <Suspense fallback={<div className="loading-pane">Loading…</div>}>
                <DesignStudio
                  key={activeDesignThread?.id ?? "none"}
                  project={project}
                  thread={activeDesignThread}
                  onOpenRail={() => setRailDrawer(true)}
                  artifacts={designArtifacts}
                  selectedArtifactId={designArtifactId}
                  onSelectArtifact={selectDesignArtifact}
                  stageKind={designStageKind}
                  onSelectStageKind={setDesignStageKind}
                  previewStatus={
                    activeDesignThread
                      ? (previewByThread[activeDesignThread.id] ?? null)
                      : null
                  }
                  onPreviewStatusChange={(st) => {
                    if (!activeDesignThread) return;
                    setPreviewByThread((m) => ({
                      ...m,
                      [activeDesignThread.id]: st,
                    }));
                  }}
                  onPreviewError={(msg) => setBanner(msg)}
                  isWorking={
                    activeDesignThread
                      ? isThreadWorking(live, activeDesignThread)
                      : false
                  }
                  draftSeed={designDraftSeed}
                  onSendFeedback={async (text) => {
                    if (!activeDesignThread) {
                      throw new Error("Select a thread in Projects first.");
                    }
                    try {
                      await api.postMessage(activeDesignThread.id, text, []);
                      await refreshMessages(activeDesignThread.id);
                    } catch (e) {
                      if (e instanceof ApiError && e.code === "unauthorized")
                        fail(e);
                      throw e;
                    }
                  }}
                  onStopTurn={async () => {
                    if (!activeDesignThread) return;
                    const sid =
                      live[activeDesignThread.id]?.session?.id ??
                      activeDesignThread.session?.id;
                    if (sid) {
                      await stopSession(sid);
                    }
                  }}
                  onBackToProjects={(approvedArtifact) => {
                    if (approvedArtifact) {
                      setApprovedDesignArtifact(approvedArtifact);
                    }
                    switchMode("projects");
                  }}
                  /* QA #12 (Design polish): one click into a clean
                     standalone design thread instead of inheriting the
                     coding conversation Design silently attached to. */
                  onNewDesignThread={handleNewDesignThread}
                />
              </Suspense>
            </ErrorBoundary>
          ) : mode === "tomte" ? (
            <ErrorBoundary
              scope="tomte workspace"
              resetKey="tomte"
            >
              <Suspense fallback={<div className="loading-pane">Loading…</div>}>
                <TomteWorkspace
                  tomtes={tomtes}
                  tomtesLoaded={tomtesLoaded}
                  selectedTomteId={selectedTomteId}
                  detail={tomteDetail}
                  detailLoading={tomteDetailLoading}
                  projects={projects ?? EMPTY_PROJECTS}
                  harnesses={harnesses ?? EMPTY_HARNESSES}
                  endpoints={endpoints ?? EMPTY_ENDPOINTS}
                  models={allModelOptions}
                  defaultModel={defaultModelName}
                  talkMessages={
                    activeTomteRecord
                      ? (msgs[activeTomteRecord.thread_id]?.messages ??
                        EMPTY_MESSAGES)
                      : EMPTY_MESSAGES
                  }
                  talkMessagesLoaded={Boolean(
                    activeTomteRecord?.thread_id &&
                      msgs[activeTomteRecord.thread_id] !== undefined &&
                      msgs[activeTomteRecord.thread_id] !== null,
                  )}
                  createOpen={tomteCreateOpen}
                  onCloseCreate={() => setTomteCreateOpen(false)}
                  onOpenCreate={() => setTomteCreateOpen(true)}
                  onRefreshTomte={refreshTomteDetail}
                  onCreateTomte={async (req) => {
                    const created = await modesApi.createTomte(req);
                    await refreshTomtes({ quiet: true });
                    selectedTomteIdRef.current = created.id;
                    setSelectedTomteId(created.id);
                    await refreshTomteDetail(created.id);
                    return created;
                  }}
                  onUpdateTomte={async (id, req) => {
                    const updated = await modesApi.updateTomte(id, req);
                    await refreshTomtes({ quiet: true });
                    await refreshTomteDetail(id);
                    return updated;
                  }}
                  onDeleteTomte={async (id) => {
                    tomteDetailGenRef.current += 1;
                    if (selectedTomteIdRef.current === id) {
                      setTomteDetail(null);
                      setTomteDetailLoading(false);
                    }
                    await modesApi.deleteTomte(id);
                    tomteDetailGenRef.current += 1;
                    if (selectedTomteIdRef.current === id) {
                      setTomteDetail(null);
                      setTomteDetailLoading(false);
                    }
                    await refreshTomtes({ quiet: true });
                  }}
                  onPauseTomte={async (id) => {
                    await modesApi.pauseTomte(id);
                    await refreshTomtes({ quiet: true });
                    await refreshTomteDetail(id);
                  }}
                  onWakeTomte={async (id) => {
                    await modesApi.wakeTomte(id);
                    await refreshTomtes({ quiet: true });
                    await refreshTomteDetail(id);
                  }}
                  onRunNow={async (id, prompt) => {
                    await modesApi.runTomteNow(id, prompt);
                    await refreshTomtes({ quiet: true });
                    await refreshTomteDetail(id);
                  }}
                  onEscalate={async (id, req) => {
                    const resp = await modesApi.escalateTomte(id, req);
                    // Sticky focus: pin the escalated thread so the
                    // refreshAll below (and onOpenEscalated's) never let the
                    // persisted selection bounce focus back to the old thread.
                    pinnedThreadSelectionRef.current = {
                      projectId: resp.project_id,
                      threadId: resp.thread.id,
                    };
                    await refreshTomtes({ quiet: true });
                    await refreshTomteDetail(id);
                    await refreshAll();
                    return resp;
                  }}
                  onOpenEscalated={(resp) => {
                    void (async () => {
                      pinnedThreadSelectionRef.current = {
                        projectId: resp.project_id,
                        threadId: resp.thread.id,
                      };
                      await refreshAll();
                      setSelectedProject(resp.project_id);
                      setSelectedThread(resp.thread.id);
                      // Explicit threadId: never let switchMode's fallback
                      // write the pre-escalation thread into the hash.
                      switchMode("projects", { threadId: resp.thread.id });
                    })();
                  }}
                  onDecideHeld={async (
                    threadId,
                    decisionId,
                    decision,
                    reason,
                    modifiedArgs,
                  ) => {
                    await api.decide(threadId, decisionId, {
                      verdict: decision,
                      ...(reason !== undefined ? { reason } : {}),
                      ...(modifiedArgs !== undefined
                        ? { modified_args: modifiedArgs }
                        : {}),
                    });
                    await refreshHeld(threadId);
                    await refreshTomtes({ quiet: true });
                    if (selectedTomteId)
                      await refreshTomteDetail(selectedTomteId);
                  }}
                  onAnswerQuestion={async (threadId, questionId, answers) => {
                    await api.respondQuestion(threadId, questionId, answers);
                    await refreshQuestions(threadId);
                    await refreshTomtes({ quiet: true });
                    if (selectedTomteId)
                      await refreshTomteDetail(selectedTomteId);
                  }}
                  onSendTalk={async (threadId, text, voiceCall, mode) => {
                    await api.postMessage(threadId, text, [], mode, voiceCall);
                    await refreshMessages(threadId);
                  }}
                  onStopTalk={async (threadId) => {
                    const sid = live[threadId]?.session?.id;
                    if (sid) {
                      await stopSession(sid);
                    }
                  }}
                  onSelectTomte={selectTomteFromRail}
                  stage={tomteStage}
                  stageFlashId={tomteStageFlashId}
                  isTiled={isTomteTiledMode}
                  onStageTomte={stageTomteFromRail}
                  onRemoveFromStage={removeFromStage}
                  onFocusStage={focusStage}
                  onToggleZoomStage={toggleZoom}
                  onReorderStage={reorderStage}
                  onToggleStageAutoFocus={toggleStageAutoFocus}
                  onExitStageGrid={exitStageGrid}
                  stageDragRef={tomteStageDragRef}
                  onOpenMobileRail={() => setRailDrawer(true)}
                  heldByThread={heldByThread}
                  runningByThread={runningByThread}
                  questionCountsByThread={questionCountsByThread}
                  previewsByThread={tomtePreviews}
                  speakingTomteId={speakingTomteId}
                />
              </Suspense>
            </ErrorBoundary>
          ) : isTiledMode ? (
            <ErrorBoundary
              scope="autotile cockpit"
              resetKey={autotile.tileIds.join(",")}
            >
              {autotileGridEl}
            </ErrorBoundary>
          ) : thread === null || project === null ? (
            <div className="empty" data-empty>
              <button
                type="button"
                className="icon-btn mobile-only empty-menu"
                aria-label="open projects"
                onClick={() => setRailDrawer(true)}
              >
                <MenuIcon />
              </button>
              <div className="empty-mark" aria-hidden>
                ◆
              </div>
              {projects !== null && projects.length === 0 ? (
                <ProjectsEmptyLanding
                  creatingChat={creatingChat}
                  onAddProject={() => {
                    setGitChoice(null);
                    setRailForm("project");
                  }}
                  onStartChat={() => void handleNewChat()}
                />
              ) : (
                <>
                  <div className="empty-title">
                    {project === null
                      ? "Select a project"
                      : "Pick up a thread, or start a new one"}
                  </div>
                  <div className="empty-sub">
                    Threads are conversations with the agent, each in its own
                    worktree.
                  </div>
                  <div className="empty-actions">
                    <button
                      type="button"
                      className="btn btn-primary"
                      disabled={projects === null || projects.length === 0}
                      onClick={() => setRailForm("thread")}
                    >
                      New thread
                    </button>
                    <button
                      type="button"
                      className="btn"
                      onClick={() => setPaletteOpen(true)}
                    >
                      Jump to… <kbd>{MOD_KEY}K</kbd>
                    </button>
                  </div>
                </>
              )}
              <FirstRunModelNudge
                projects={projects}
                endpoints={endpoints}
                harnesses={harnesses}
                compact={projects !== null && projects.length > 0}
                dismissed={modelNudgeDismissed}
                onConnectAi={() => setProviderWizardOpen(true)}
                onOpenModelSettings={() => {
                  window.location.hash = "#settings/endpoints";
                }}
                onDismiss={
                  projects !== null && projects.length > 0
                    ? () => setModelNudgeDismissed(true)
                    : undefined
                }
              />
            </div>
          ) : (
            <ErrorBoundary scope="thread view" resetKey={thread.id}>
              <ThreadView
                thread={thread}
                project={project}
                loopRefreshTick={loopTickByThread[thread.id] ?? 0}
                gitRefreshTick={gitTickByThread[thread.id] ?? 0}
                allProjects={projects ?? EMPTY_PROJECTS}
                onRefreshCompanions={async () => {
                  const ps = await api.listProjects();
                  setProjects(ps);
                  await refreshThreads(project.id);
                }}
                live={liveState}
                endpoints={endpoints}
                harnesses={harnesses}
                msgs={msgs[thread.id] ?? null}
                artifacts={artifacts[thread.id] ?? EMPTY_ARTIFACTS}
                onDeleteArtifact={deleteArtifact}
                swarmParentId={swarmParentId ?? thread.id}
                swarmParentTitle={
                  swarmParentThread
                    ? threadDisplayTitle(swarmParentThread)
                    : threadDisplayTitle(thread)
                }
                swarmParentRunning={swarmParentRunning}
                backToMainId={backToMainId}
                backToMainTitle={
                  backToMainThread
                    ? threadDisplayTitle(backToMainThread)
                    : swarmParentThread
                      ? threadDisplayTitle(swarmParentThread)
                      : threadDisplayTitle(thread)
                }
                childTitlesById={childTitlesById}
                childTasks={swarmChildTasks}
                onCancelChildTask={async (taskId) => {
                  if (
                    taskId.startsWith("launched:") ||
                    taskId.startsWith("child:")
                  ) {
                    const targetId = taskId.slice(taskId.indexOf(":") + 1);
                    const target = allLoadedThreads.find(
                      (t) => t.id === targetId,
                    );
                    const sesId =
                      liveStore.getSession(targetId)?.id ?? target?.session?.id;
                    if (sesId) {
                      await stopSession(sesId);
                    }
                    return;
                  }
                  const parentId = swarmParentId ?? thread.id;
                  const rawTask = (
                    childTasks[parentId] ?? EMPTY_CHILD_TASKS
                  ).find((t) => t.id === taskId);
                  if (
                    rawTask &&
                    rawTask.state !== "queued" &&
                    rawTask.state !== "running" &&
                    rawTask.child_thread_id
                  ) {
                    const target = allLoadedThreads.find(
                      (t) => t.id === rawTask.child_thread_id,
                    );
                    const sesId =
                      liveStore.getSession(rawTask.child_thread_id)?.id ??
                      target?.session?.id;
                    if (sesId) {
                      await stopSession(sesId);
                    }
                    return;
                  }
                  await cancelChildTask(parentId, taskId);
                }}
                onDelegateChildTask={(body) =>
                  delegateChildTask(swarmParentId ?? thread.id, body)
                }
                onSelectThread={jumpToThread}
                threadPulls={threadPulls[thread.id]?.pulls ?? EMPTY_PULLS}
                prViewerLogin={threadPulls[thread.id]?.viewer_login ?? ""}
                onLinkPull={(url) => linkThreadPull(thread.id, url)}
                onUnlinkPull={(prId) => unlinkThreadPull(thread.id, prId)}
                onWatchPull={(prId) => watchThreadPull(thread.id, prId)}
                onUnwatchPull={(prId) => unwatchThreadPull(thread.id, prId)}
                onPullAction={(prId, action, note, opts) =>
                  runThreadPullAction(thread.id, prId, action, note, opts)
                }
                secretReqs={secretReqs[thread.id] ?? EMPTY_SECRETS}
                onSubmitSecret={(reqId, val) =>
                  submitSecretRequest(thread.id, reqId, val)
                }
                onCancelSecret={(reqId, reason) =>
                  cancelSecretRequest(thread.id, reqId, reason)
                }
                userQuestions={userQuestions[thread.id] ?? EMPTY_QUESTIONS}
                onRespondQuestion={(qId, ans) =>
                  respondQuestion(thread.id, qId, ans)
                }
                onCancelQuestion={(qId, reason) =>
                  cancelQuestion(thread.id, qId, reason)
                }
                threadSends={threadSends[thread.id] ?? EMPTY_SENDS}
                scheduledTasks={scheduledTasks[project.id] ?? EMPTY_SCHEDULES}
                onRefreshSchedules={() => refreshScheduledTasks(project.id)}
                onRefreshThreads={() => void refreshThreads(project.id)}
                previewStatus={previewByThread[thread.id] ?? null}
                onPreviewStatusChange={(st) =>
                  setPreviewByThread((m) => ({ ...m, [thread.id]: st }))
                }
                queued={queued[thread.id] ?? EMPTY_QUEUED}
                onEditQueue={(qid, text) => editQueueItem(thread.id, qid, text)}
                onCancelQueue={(qid) => cancelQueueItem(thread.id, qid)}
                onReorderQueue={(ids) => reorderQueue(thread.id, ids)}
                onPromoteQueue={(qid) => promoteQueueItem(thread.id, qid)}
                onFork={async (body) => {
                  const res = await api.forkThread(thread.id, body);
                  await refreshThreads(project.id);
                  setSelectedThread(res.thread.id);
                }}
                onMergeBack={async (body) => {
                  await api.mergeBackThread(thread.id, body);
                  await refreshThreads(project.id);
                }}
                onSend={(text, atts, mode) =>
                  sendMessage(thread.id, text, atts, mode)
                }
                onPatch={(body) => void patchThreadSelectors(thread.id, body)}
                onRefreshProbe={(id) => void refreshEndpointProbe(id)}
                onConnect={(name, url, key) =>
                  connectEndpoint(thread.id, name, url, key)
                }
                onDecide={(decisionId, body) =>
                  decideHeld(thread.id, decisionId, body)
                }
                leases={leasesByThread[thread.id] ?? EMPTY_LEASES}
                onRevokeLease={(leaseId) => revokeLease(thread.id, leaseId)}
                onError={fail}
                onOpenRail={() => setRailDrawer(true)}
                onRestore={() => void unarchiveThread(project.id, thread.id)}
                onStop={(sid) => void stopSession(sid)}
                voiceAutoSpeak={chatAutoSpeak}
                onToggleVoiceAutoSpeak={toggleChatAutoSpeak}
                voiceSummarize={chatVoiceSummarize}
                onToggleVoiceSummarize={toggleChatVoiceSummarize}
                voiceSpeaking={chatSpeaking}
                onStopVoiceSpeaking={stopChatSpeaking}
                voice={chatVoice || undefined}
                voices={chatVoiceOptions}
                onChangeVoice={handleChangeChatVoice}
                approvedDesignArtifact={approvedDesignArtifact}
                onClearApprovedDesign={() => setApprovedDesignArtifact(null)}
                palettePanelRequest={palettePanelRequest}
                onPalettePanelHandled={() => setPalettePanelRequest(null)}
                schedulesPanelRequest={schedulesPanelRequest}
                onSchedulesPanelHandled={() => setSchedulesPanelRequest(null)}
                gitReviewRequest={gitReviewRequest}
                onGitReviewHandled={() => setGitReviewRequest(null)}
                composerInsert={insertForThread(thread.id)}
                onAskCode={handleAskCode}
                onConsumeComposerInsert={handleConsumeComposerInsert}
                canAutotile={autotileEligibleThreads.length >= 2}
                onToggleAutotile={handleToggleAutotile}
              />
            </ErrorBoundary>
          )}
        </>
      )}
    </main>
  );

  // Wave 3B: on desktop the top bar's ☰ collapses the rail (the rail is
  // mounted off-viewport and slides via transform); on phone the same
  // trigger opens the drawer (railDrawer).
  const toggleRail = (): void => {
    if (isPhone) {
      setRailDrawer((o) => !o);
    } else {
      setRailCollapsed((c) => !c);
    }
  };
  const children: React.ReactNode[] =
    railDock === "right" ? [viewEl, railEl] : [railEl, viewEl];

  const closeRailForm = (): void => {
    if (!canDismissRailDialog({ projectSubmitting, gitChoiceSubmitting })) {
      return;
    }
    setRailForm(null);
    setGitChoice(null);
    setGitChoiceModel("");
    setGitChoiceEndpointId(undefined);
    setGitChoiceError(null);
  };

  return (
    <div className="app-root" data-app-root>
      <CopyMenu />
      {/* Wave 3.7 QA (Track Q3): the staging env banner lives in normal
          flow directly above the top bar (inside .app-root, which is a
          flex column) — it pushes the top bar down instead of covering it
          with a fixed overlay that blocked navigation clicks. */}
      {envBanner !== null && (
        <div className="banner-staging" role="status">
          {envBanner}
          {envBannerSha ? ` · ${envBannerSha}` : ""}
        </div>
      )}
      <AppTopBar
        mode={mode}
        onModeChange={switchMode}
        onModeChangePhone={() => setRailDrawer(false)}
        tomteNeedsCount={tomteNeedsCount}
        updateAvailable={updateAvailable}
        onUpdateChipClick={() => {
          window.location.hash = "#settings/updates";
        }}
        railDock={railDock}
        dockOpen={dockOpen}
        dockWrapRef={dockWrapRef}
        onToggleDock={() => setDockOpen((o) => !o)}
        onDockChange={(d) => {
          setDock(d);
          setDockOpen(false);
        }}
        onOpenPalette={() => setPaletteOpen(true)}
        onToggleRail={toggleRail}
        railCollapsed={railCollapsed}
        accountSignedIn={accountSignedIn}
        accountAuthMode={setupStatus?.auth_mode}
        profileUser={profileUser}
        onProfileMenuOpen={handleProfileMenuOpen}
        onOpenAccountSettings={() => {
          window.location.hash = "#settings/account";
        }}
        onOpenPhonePairing={() => {
          // Wave 3.9 (Track D1): the Phone Pairing card lives in Account &
          // Security now, not the MCP section.
          window.location.hash = "#settings/account";
        }}
        onSignOut={handleTopBarSignOut}
      />
      <div className="app-body">
        <div className="shell shell-v">
          {children.filter((c) => c !== null)}
          {railDrawer && (
            <div
              className="drawer-backdrop mobile-only"
              aria-hidden
              onClick={() => setRailDrawer(false)}
            />
          )}
          {paletteOpen && (
            <Suspense fallback={null}>
              <ThreadPalette
                projects={projects ?? EMPTY_PROJECTS}
                threads={threads}
                live={live}
                chats={chats}
                tomtes={tomtes}
                onClose={() => setPaletteOpen(false)}
                onPick={(pid: string, tid: string) => {
                  setPaletteOpen(false);
                  setSelectedProject(pid);
              setSelectedThread(tid);
              switchMode("projects", { threadId: tid });
            }}
            onAction={(actionId: string) => {
              setPaletteOpen(false);
              handlePaletteAction(actionId);
            }}
          />
            </Suspense>
          )}
        </div>
        {rightRailOpen ? (
          <Suspense fallback={null}>
            <RightRailDrawer
              open={rightRailOpen}
              onToggleOpen={toggleRightRail}
              onLinkPull={
                thread
                  ? (url) => linkThreadPull(thread.id, url)
                  : async () => false
              }
              threads={threads}
              live={live}
              tomtes={tomtes}
              threadPulls={threadPulls}
              scheduledTasks={scheduledTasks}
              userQuestions={userQuestions}
              secretReqs={secretReqs}
              selectedThreadId={selectedThread}
              highlightLaneId={laneHighlightKey}
              laneRefreshKey={laneRefreshKey}
              voice={chatVoice}
              voices={chatVoiceOptions}
              onChangeVoice={handleChangeChatVoice}
              onSelectThread={handleRightRailSelectThread}
              onSelectTomte={handleRightRailSelectTomte}
              onSelectLaneOccupant={handleLaneSelectOccupant}
            />
          </Suspense>
        ) : (
          <button
            type="button"
            className="rr-edge-tab"
            data-right-rail-toggle
            aria-expanded={false}
            aria-label="Open telemetry and widgets drawer"
            title="Open Telemetry & Widgets (])"
            onClick={toggleRightRail}
          >
            <span className="rr-edge-tab-grip" aria-hidden="true" />
          </button>
        )}
      </div>
      <MobileBottomTabs
        mode={mode}
        onModeChange={switchMode}
        onModeChangePhone={() => setRailDrawer(false)}
        tomteNeedsCount={tomteNeedsCount}
      />
      {(railForm !== null || gitChoice !== null) && (
        <div
          className="dialog-backdrop"
          onMouseDown={(ev) => {
            if (
              ev.target === ev.currentTarget &&
              canDismissRailDialog({ projectSubmitting, gitChoiceSubmitting })
            ) {
              closeRailForm();
            }
          }}
          onKeyDown={(ev) => {
            if (
              ev.key === "Escape" &&
              canDismissRailDialog({ projectSubmitting, gitChoiceSubmitting })
            ) {
              closeRailForm();
            }
          }}
        >
          <div
            className="dialog"
            role="dialog"
            aria-label={railForm === "thread" ? "new thread" : "add project"}
            onClick={(ev) => ev.stopPropagation()}
          >
            {railForm === "thread" && gitChoice === null ? (
              <Suspense fallback={null}>
                <NewThreadForm
                  projects={(projects ?? EMPTY_PROJECTS).filter(
                    (p) => !p.archived_at,
                  )}
                  endpoints={endpoints}
                  harnesses={harnesses}
                  selectedProject={selectedProject}
                  onCancel={closeRailForm}
                  onCreate={(
                    projectId,
                    title,
                    model,
                    workspaceStrategy,
                    harnessId,
                  ) =>
                    void createThread(
                      projectId,
                      title,
                      model,
                      workspaceStrategy,
                      harnessId,
                    )
                  }
                />
              </Suspense>
            ) : gitChoice !== null ? (
              <div className="form dialog-form">
                <div className="dialog-title">Not a git repository</div>
                <div className="meta">{gitChoice}</div>
                {gitChoiceError && (
                  <div className="dialog-error" role="alert" data-dialog-error>
                    {gitChoiceError}
                  </div>
                )}
                <div
                  className="btn-row"
                  style={{ justifyContent: "flex-start" }}
                >
                  <button
                    className="btn btn-primary"
                    disabled={gitChoiceSubmitting}
                    onClick={() => {
                      void (async () => {
                        setGitChoiceSubmitting(true);
                        setGitChoiceError(null);
                        const errMsg = await createProject(
                          gitChoice,
                          gitChoiceModel,
                          {
                            git_init_confirmed: true,
                            ...(gitChoiceEndpointId
                              ? { endpoint_id: gitChoiceEndpointId }
                              : {}),
                          },
                        );
                        setGitChoiceSubmitting(false);
                        if (errMsg) setGitChoiceError(errMsg);
                      })();
                    }}
                  >
                    {gitChoiceSubmitting ? "Adding…" : "Initialize git"}
                  </button>
                  <button
                    className="btn"
                    disabled={gitChoiceSubmitting}
                    onClick={() => {
                      void (async () => {
                        setGitChoiceSubmitting(true);
                        setGitChoiceError(null);
                        const errMsg = await createProject(
                          gitChoice,
                          gitChoiceModel,
                          {
                            git_init_declined: true,
                            ...(gitChoiceEndpointId
                              ? { endpoint_id: gitChoiceEndpointId }
                              : {}),
                          },
                        );
                        setGitChoiceSubmitting(false);
                        if (errMsg) setGitChoiceError(errMsg);
                      })();
                    }}
                  >
                    Open read-only
                  </button>
                  <button
                    className="btn-ghost"
                    type="button"
                    disabled={gitChoiceSubmitting}
                    onClick={closeRailForm}
                  >
                    Cancel
                  </button>
                </div>
              </div>
            ) : (
              <Suspense fallback={null}>
                <NewProjectForm
                  endpoints={endpoints}
                  onCancel={closeRailForm}
                  onSubmittingChange={setProjectSubmitting}
                  onCreate={(path, model, repoUrl, endpointId) =>
                    createProject(path, model, {
                      ...(repoUrl ? { repo_url: repoUrl } : {}),
                      ...(endpointId ? { endpoint_id: endpointId } : {}),
                    })
                  }
                />
              </Suspense>
            )}
          </div>
        </div>
      )}
      {projectSettingsId !== null &&
        (() => {
          const target = (projects ?? EMPTY_PROJECTS).find(
            (p) => p.id === projectSettingsId,
          );
          if (!target) return null;
          return (
            <Suspense fallback={null}>
              <ProjectSettingsModal
                project={target}
                allProjects={projects ?? EMPTY_PROJECTS}
                endpoints={endpoints}
                onClose={() => setProjectSettingsId(null)}
                onRefresh={refreshAll}
                onArchive={archiveProject}
                onUnarchive={unarchiveProject}
              />
            </Suspense>
          );
        })()}
    </div>
  );
}

// P1-10b: the root wraps the whole app in <VoiceProvider>, which owns the
// single voice status probe + offline 45s/focus recovery loop. Multiple
// mounted <VoiceControls /> instances read it through useVoiceStatus()
// instead of probing independently.
export default function App() {
  return (
    <VoiceProvider>
      <AppInner />
    </VoiceProvider>
  );
}

// Exported for AppInner and vitest: the SCHEDULED sidebar's scheduled-task
// row (DeleteAction 2-step delete + paused badge).
export const ScheduledTaskRow = memo(function ScheduledTaskRow({
  task,
  projectLabel,
  summary,
  onSelect,
  onDelete,
}: {
  task: ScheduledTask;
  projectLabel: string;
  summary: string;
  onSelect?: () => void;
  onDelete: () => void;
}) {
  return (
    <div
      className="thread-row"
      role="button"
      tabIndex={0}
      title={task.title || task.id}
      data-scheduled-task={task.id}
      onClick={onSelect}
      onKeyDown={
        onSelect
          ? (ev) => {
              if (ev.target !== ev.currentTarget) {
                return;
              }
              if (ev.key === "Enter" || ev.key === " ") {
                ev.preventDefault();
                onSelect();
              }
            }
          : undefined
      }
    >
      <span className="dot dot-idle" aria-hidden />
      <span className="grow">
        <span className="title">{task.title || task.id}</span>
        <span className="scheduled-row-meta">{projectLabel}</span>
      </span>
      <span className="meta" data-scheduled-task-summary={task.id}>
        {!task.enabled && (
          <span
            className="row-badge row-paused"
            data-scheduled-task-paused={task.id}
          >
            paused
          </span>
        )}
        {summary}
      </span>
      <span className="row-actions" data-scheduled-task-actions={task.id}>
        <DeleteAction
          name={task.title || task.id}
          title="deletes this scheduled task"
          onDelete={onDelete}
          attrs={{ "data-delete-scheduled-task": task.id }}
        />
      </span>
    </div>
  );
});

// Exported for AppInner and vitest: the SCHEDULED sidebar's kind="scheduled"
// thread row with its non-overlapping inline Archive / 2-step Delete actions.
export const ScheduledThreadRow = memo(function ScheduledThreadRow({
  thread,
  selected = false,
  dotClass = "dot dot-idle",
  status = "idle",
  projectLabel,
  onSelect,
  onArchive,
  onDelete,
}: {
  thread: Thread;
  selected?: boolean;
  dotClass?: string;
  status?: string;
  projectLabel?: string;
  onSelect: () => void;
  onArchive?: () => void;
  onDelete?: () => void;
}) {
  const displayTitle = threadDisplayTitle(thread);
  return (
    <div
      className={"thread-row" + (selected ? " selected" : "")}
      role="button"
      tabIndex={0}
      title={thread.title || thread.id}
      data-scheduled-thread={thread.id}
      data-scheduled-status={status}
      onClick={onSelect}
      onKeyDown={(ev) => {
        if (ev.target !== ev.currentTarget) {
          return;
        }
        if (ev.key === "Enter" || ev.key === " ") {
          ev.preventDefault();
          onSelect();
        }
      }}
    >
      <span className={dotClass} aria-hidden />
      <span className="grow">
        <span className="title">{displayTitle}</span>
        {projectLabel && (
          <span className="scheduled-row-meta">{projectLabel}</span>
        )}
      </span>
      <span className="meta">{status}</span>
      {(onArchive || onDelete) && (
        <span
          className="row-actions"
          data-scheduled-thread-actions={thread.id}
        >
          {onArchive && (
            <RowAction
              label="Archive"
              icon={<ArchiveIcon />}
              attrs={{ "data-archive-scheduled-thread": thread.id }}
              onClick={onArchive}
            />
          )}
          {onDelete && (
            <DeleteAction
              name={displayTitle}
              onDelete={onDelete}
              attrs={{ "data-delete-scheduled-thread": thread.id }}
            />
          )}
        </span>
      )}
    </div>
  );
});

function ProjectStarIcon({ filled }: { filled?: boolean }) {
  return (
    <svg viewBox="0 0 16 16" width="12" height="12" aria-hidden="true">
      <path
        d="M8 2.1l1.8 3.7 4.1.6-3 2.9.7 4.1L8 11.4l-3.6 2 .7-4.1-3-2.9 4.1-.6z"
        fill={filled ? "currentColor" : "none"}
        stroke="currentColor"
        strokeWidth="1.25"
        strokeLinejoin="round"
      />
    </svg>
  );
}

// A row action: compact fixed-width icon button with tooltip & a11y label.
function RowAction({
  label,
  icon,
  onClick,
  attrs,
}: {
  label: string;
  icon: React.ReactNode;
  onClick: () => void;
  attrs?: Record<string, string>;
}) {
  return (
    <button
      type="button"
      className="row-act"
      aria-label={label}
      title={label}
      {...(attrs ?? {})}
      onMouseDown={(ev) => ev.stopPropagation()}
      onClick={(ev) => {
        ev.stopPropagation();
        onClick();
      }}
    >
      {icon}
    </button>
  );
}

// Delete in two steps: the trash arms it, the second click ("Delete?")
// does it. It disarms after a few seconds, on Escape, or when focus leaves.
function DeleteAction({
  name,
  onDelete,
  attrs,
  title = "deletes the thread, its transcript and its worktree; the branch is kept",
}: {
  name: string;
  onDelete: () => void;
  attrs?: Record<string, string>;
  title?: string;
}) {
  const [armed, setArmed] = useState(false);
  useEffect(() => {
    if (!armed) return;
    const t = window.setTimeout(() => setArmed(false), 4000);
    return () => window.clearTimeout(t);
  }, [armed]);
  if (armed) {
    return (
      <button
        type="button"
        className="row-act row-act-confirm"
        data-delete-confirm
        aria-label={`confirm delete ${name}`}
        title={title}
        autoFocus
        onMouseDown={(ev) => ev.stopPropagation()}
        onBlur={() => setArmed(false)}
        onKeyDown={(ev) => {
          if (ev.key === "Escape") {
            ev.stopPropagation();
            setArmed(false);
          }
        }}
        onClick={(ev) => {
          ev.stopPropagation();
          setArmed(false);
          onDelete();
        }}
      >
        Delete?
      </button>
    );
  }
  return (
    <RowAction
      label="Delete"
      icon={<TrashIcon />}
      attrs={attrs}
      onClick={() => setArmed(true)}
    />
  );
}

export const ThreadRow = memo(function ThreadRow({
  thread,
  selected,
  held,
  secretPending,
  questionPending,
  liveSession,
  liveSubCount,
  child,
  subagentDepth,
  subagentStatus,
  lanePill,
  archived,
  note,
  rowAttrs,
  onSelect,
  onDismiss,
  onArchive,
  onRestore,
  onDelete,
  autotileSlot,
  autotileAddHidden,
  onAutotileDragStart,
  onAutotileDragEnd,
  onAutotileFocus,
  onAutotileAdd,
}: {
  thread: Thread;
  selected: boolean;
  held: boolean;
  secretPending?: boolean;
  questionPending?: boolean;
  liveSession: { id: string; status: string; model: string } | null;
  liveSubCount?: number;
  // child (Task 9.6 / workbench-008): an active/attention-needed subagent row
  // nested under its parent in the rail.
  child?: boolean;
  subagentDepth?: number;
  subagentStatus?: SubagentStatus;
  lanePill?: string | null;
  // archived rows sit in the Archived section: restore instead of archive.
  archived?: boolean;
  // A quiet right-hand note (the archived age, the project name).
  note?: string;
  rowAttrs?: Record<string, string>;
  // Multi-Stream Autotile cockpit wiring (Wave 2). Undefined outside the
  // Projects workspace or for archived rows — the row behaves exactly as
  // before (zero single-stream regression).
  autotileSlot?: number | null;
  autotileAddHidden?: boolean;
  onAutotileDragStart?: (ev: React.DragEvent, threadId: string) => void;
  onAutotileDragEnd?: () => void;
  onAutotileFocus?: (threadId: string) => void;
  onAutotileAdd?: (threadId: string) => void;
  onSelect: () => void;
  onDismiss?: () => void;
  onArchive?: () => void;
  onRestore?: () => void;
  onDelete: () => void;
}) {
  const live = liveSession !== null || subagentStatus === "running";
  const queued = subagentStatus === "queued";
  const failed = subagentStatus === "failed";
  const subLive = (liveSubCount ?? 0) > 0;
  const dotClass = failed
    ? "dot dot-err"
    : held || secretPending || questionPending
      ? "dot dot-held"
      : live || subLive
        ? "dot dot-live"
        : queued
          ? "dot dot-queued"
          : "dot dot-idle";
  const canAutotileDrag = onAutotileDragStart !== undefined && !archived;
  const isTiled = autotileSlot !== undefined && autotileSlot !== null;
  const displayTitle = threadDisplayTitle(thread);
  return (
    <div
      className={
        "thread-row" +
        (selected ? " selected" : "") +
        (held ? " held" : "") +
        (failed ? " subagent-failed" : "") +
        (child ? " child subagent-row" : "") +
        (archived ? " settled-row" : "") +
        (isTiled ? " autotile-tiled" : "")
      }
      role="button"
      tabIndex={0}
      onClick={() => {
        // A tiled row click aims at the existing tile (focus + flash); an
        // untiled row keeps the ordinary single-stream selection.
        if (isTiled && onAutotileFocus !== undefined) {
          onAutotileFocus(thread.id);
          return;
        }
        onSelect();
      }}
      onKeyDown={(ev) => {
        if (ev.target !== ev.currentTarget) {
          return;
        }
        if (ev.key === "Enter" || ev.key === " ") {
          ev.preventDefault();
          if (isTiled && onAutotileFocus !== undefined) {
            onAutotileFocus(thread.id);
            return;
          }
          onSelect();
        }
      }}
      draggable={canAutotileDrag}
      onDragStart={
        canAutotileDrag
          ? (ev) => {
              onAutotileDragStart?.(ev, thread.id);
            }
          : undefined
      }
      onDragEnd={canAutotileDrag ? () => onAutotileDragEnd?.() : undefined}
      title={lanePill ? `${displayTitle} (${lanePill})` : displayTitle}
      {...(rowAttrs ?? { "data-thread-row": thread.id })}
      {...(child ? { "data-thread-child": thread.id } : {})}
      {...(child && subagentStatus
        ? { "data-subagent-status": subagentStatus }
        : {})}
      {...(child && subagentDepth !== undefined
        ? { "data-subagent-depth": String(subagentDepth) }
        : {})}
      {...(isTiled ? { "data-thread-tile-badge": String(autotileSlot) } : {})}
    >
      {!archived &&
        (child &&
        live &&
        !held &&
        !secretPending &&
        !questionPending &&
        !failed ? (
          <span className="subagent-spinner" aria-hidden />
        ) : (
          <span className={dotClass} aria-hidden />
        ))}
      <span className="grow">
        {child && lanePill && (
          <span className="chip subagent-lane-pill" data-subagent-lane>
            {lanePill}
          </span>
        )}
        <span className="title">{displayTitle}</span>
      </span>
      {held ? (
        <span className="pill pill-stopping row-badge" data-held>
          held
        </span>
      ) : secretPending ? (
        <span className="pill pill-stopping row-badge" data-secret-pending>
          secret
        </span>
      ) : questionPending ? (
        <span className="pill pill-stopping row-badge" data-question-pending>
          question
        </span>
      ) : failed ? (
        <span className="pill pill-failed row-badge" data-subagent-failed>
          failed
        </span>
      ) : queued ? (
        <span className="row-badge row-queued">queued</span>
      ) : live ? (
        <span className="row-badge row-working">
          working{subLive ? ` · +${liveSubCount}` : ""}
        </span>
      ) : subLive ? (
        <span className="row-badge row-working">{liveSubCount} sub</span>
      ) : !archived &&
        (thread.attention_state === "watching" ||
          (thread.watched_pr_count ?? 0) > 0) ? (
        <span className="pill pill-watching row-badge" data-watching>
          watching
          {(thread.watched_pr_count ?? 0) > 1
            ? ` ${thread.watched_pr_count}`
            : ""}
        </span>
      ) : note !== undefined && note !== "" ? (
        <span className="row-badge row-note">{note}</span>
      ) : null}
      {isTiled && (
        <span
          className="autotile-row-slot"
          data-thread-tile-slot={String(autotileSlot)}
        >
          #{autotileSlot}
        </span>
      )}
      <span className="row-actions" data-thread-row-actions>
        {!isTiled && !autotileAddHidden && onAutotileAdd !== undefined && (
          <RowAction
            label="Add to autotile grid"
            icon={<PlusIcon />}
            attrs={{
              "data-thread-tile-add": thread.id,
              title: "Add to autotile grid",
            }}
            onClick={() => onAutotileAdd(thread.id)}
          />
        )}
        {onDismiss && (
          <RowAction
            label="Dismiss"
            icon={<CloseIcon />}
            attrs={{ "data-dismiss-subagent": thread.id }}
            onClick={onDismiss}
          />
        )}
        {archived
          ? onRestore && (
              <RowAction
                label="Restore"
                icon={<RestoreIcon />}
                attrs={{ "data-restore-thread": thread.id }}
                onClick={onRestore}
              />
            )
          : onArchive && (
              <RowAction
                label="Archive"
                icon={<ArchiveIcon />}
                attrs={{ "data-archive-thread": thread.id }}
                onClick={onArchive}
              />
            )}
        {!live && (
          <DeleteAction
            name={displayTitle}
            onDelete={onDelete}
            attrs={{ "data-delete-thread": thread.id }}
          />
        )}
      </span>
    </div>
  );
});

function ThreadView({
  thread,
  project,
  loopRefreshTick,
  gitRefreshTick,
  allProjects,
  onRefreshCompanions,
  live,
  endpoints,
  harnesses,
  msgs,
  artifacts,
  onDeleteArtifact,
  swarmParentId,
  swarmParentTitle,
  swarmParentRunning,
  backToMainId,
  backToMainTitle,
  childTitlesById,
  childTasks,
  onCancelChildTask,
  onDelegateChildTask,
  onSelectThread,
  threadPulls,
  prViewerLogin,
  onLinkPull,
  onUnlinkPull,
  onWatchPull,
  onUnwatchPull,
  onPullAction,
  secretReqs,
  onSubmitSecret,
  onCancelSecret,
  userQuestions,
  onRespondQuestion,
  onCancelQuestion,
  threadSends,
  scheduledTasks,
  onRefreshSchedules,
  onRefreshThreads,
  previewStatus,
  onPreviewStatusChange,
  queued,
  onEditQueue,
  onCancelQueue,
  onReorderQueue,
  onPromoteQueue,
  onFork,
  onMergeBack,
  onSend,
  onPatch,
  onRefreshProbe,
  onConnect,
  onDecide,
  leases,
  onRevokeLease,
  onError,
  onStop,
  onOpenRail,
  onRestore,
  approvedDesignArtifact,
  onClearApprovedDesign,
  palettePanelRequest,
  onPalettePanelHandled,
  schedulesPanelRequest,
  onSchedulesPanelHandled,
  gitReviewRequest,
  onGitReviewHandled,
  composerInsert,
  onAskCode,
  onConsumeComposerInsert,
  canAutotile = false,
  onToggleAutotile,
  voiceAutoSpeak,
  onToggleVoiceAutoSpeak,
  voiceSummarize,
  onToggleVoiceSummarize,
  voiceSpeaking,
  onStopVoiceSpeaking,
  voice,
  voices,
  onChangeVoice,
}: {
  thread: Thread;
  project: Project;
  loopRefreshTick: number;
  gitRefreshTick: number;
  allProjects: Project[];
  onRefreshCompanions: () => Promise<void>;
  live: ThreadLiveStatus | undefined;
  endpoints: InferenceEndpoint[] | null;
  harnesses: HarnessInfo[] | null;
  msgs: MessagesResponse | null;
  artifacts: VisualArtifact[];
  onDeleteArtifact: (threadId: string, artifactId: string) => Promise<void>;
  swarmParentId: string;
  swarmParentTitle: string;
  swarmParentRunning: boolean;
  backToMainId: string | null;
  backToMainTitle: string;
  childTitlesById: Record<string, string>;
  childTasks: ChildTask[];
  onCancelChildTask: (taskId: string) => Promise<void>;
  onDelegateChildTask: (body: CreateThreadTaskRequest) => Promise<void>;
  onSelectThread: (threadId: string) => void;
  threadPulls: ThreadPullRequest[];
  /** Logged-in Gitea user, for self-authored PR detection. */
  prViewerLogin?: string;
  onLinkPull: (url: string) => Promise<boolean>;
  onUnlinkPull: (prId: string) => Promise<void>;
  onWatchPull: (prId: string) => Promise<void>;
  onUnwatchPull: (prId: string) => Promise<void>;
  onPullAction: (
    prId: string,
    action: PrActionKind,
    note?: string,
    opts?: { merge_method?: "merge" | "squash" | "rebase"; delete_branch?: boolean },
  ) => Promise<void>;
  secretReqs: SecretRequest[];
  onSubmitSecret: (reqId: string, value: string) => Promise<void>;
  onCancelSecret: (reqId: string, reason?: string) => Promise<void>;
  userQuestions: UserQuestion[];
  onRespondQuestion: (
    qId: string,
    answers: Record<string, string | string[]>,
  ) => Promise<void>;
  onCancelQuestion: (qId: string, reason?: string) => Promise<void>;
  threadSends: ThreadSendRecord[];
  scheduledTasks: ScheduledTask[];
  onRefreshSchedules: () => Promise<void>;
  onRefreshThreads: () => void;
  previewStatus: PreviewStatusResponse | null;
  onPreviewStatusChange: (next: PreviewStatusResponse) => void;
  queued: QueuedMessage[];
  onEditQueue: (queueId: string, text: string) => Promise<void>;
  onCancelQueue: (queueId: string) => Promise<void>;
  onReorderQueue: (itemIds: string[]) => Promise<void>;
  onPromoteQueue: (queueId: string) => Promise<void>;
  onFork: (body: { title?: string; message?: string }) => Promise<void>;
  onMergeBack: (body: {
    summary?: string;
    archive_source?: boolean;
  }) => Promise<void>;
  onSend: (
    text: string,
    attachments: MessageAttachment[],
    mode?: "steer" | "queue",
  ) => Promise<boolean>;
  onPatch: (body: Record<string, unknown>) => void;
  onRefreshProbe: (id: string) => void;
  onConnect: (name: string, url: string, key: string) => Promise<void>;
  onDecide: (
    decisionId: string,
    body: {
      verdict: "approve" | "reject" | "modify";
      reason?: string;
      modified_args?: Record<string, unknown>;
      grant?: string;
    },
  ) => Promise<boolean>;
  leases: TrustLease[];
  onRevokeLease: (leaseId: string) => Promise<void>;
  onError: (message: string) => void;
  onStop: (sessionId: string) => void;
  voiceAutoSpeak: boolean;
  onToggleVoiceAutoSpeak: (next: boolean) => void;
  voiceSummarize: boolean;
  onToggleVoiceSummarize: (next: boolean) => void;
  voiceSpeaking: boolean;
  onStopVoiceSpeaking: () => void;
  voice?: string;
  voices?: VoiceOption[];
  onChangeVoice?: (voiceId: string) => void;
  onOpenRail: () => void;
  onRestore: () => void;
  approvedDesignArtifact?: VisualArtifact | null;
  onClearApprovedDesign?: () => void;
  /** "git" | "prs" when the command bar asked for this thread's panel. */
  palettePanelRequest: null | "git" | "prs";
  onPalettePanelHandled: () => void;
  schedulesPanelRequest: null | { projectId: string; nonce: number };
  onSchedulesPanelHandled: () => void;
  gitReviewRequest?: null | { threadId: string; file?: string; nonce: number };
  onGitReviewHandled?: () => void;
  composerInsert: { threadId: string; nonce: number; text: string } | null;
  onAskCode: (threadId: string, text: string) => void;
  onConsumeComposerInsert: (nonce: number) => void;
  canAutotile?: boolean;
  onToggleAutotile?: () => void;
}) {
  const session = live?.session ?? null;
  const running = session?.status === "running";
  const isPhone = useIsPhone();
  const [sidePanel, setSidePanel] = useState<
    null | "git" | "schedules" | "browser"
  >(null);
  const [diffNavRequest, setDiffNavRequest] =
    useState<DiffNavigationRequest | null>(null);
  const diffNavNonceRef = useRef(0);
  // B5: Tag panel-derived worktree head with the active turn epoch so a stale
  // panel/cached head can NEVER override a newer msgs.worktree_head after a
  // subsequent turn completes.
  const turnEpoch = `${thread.id}:${msgs?.turns.length ?? 0}:${msgs?.worktree_head ?? ""}:${live?.stoppedSessionId ?? ""}:${gitRefreshTick}`;
  const [panelWorktreeHead, setPanelWorktreeHead] =
    useState<TaggedWorktreeHead | null>(null);
  useEffect(() => {
    setDiffNavRequest(null);
    setPanelWorktreeHead(null);
  }, [thread.id]);
  useEffect(() => {
    setPanelWorktreeHead((cur) =>
      cur && cur.epoch === turnEpoch ? cur : null,
    );
  }, [turnEpoch]);
  const currentWorktreeHead = reconcileWorktreeHead({
    msgsHead: msgs?.worktree_head ?? null,
    panelHead: panelWorktreeHead,
    currentEpoch: turnEpoch,
  });
  const handlePanelWorktreeHeadChange = useCallback(
    (head: string, order = 0) => {
      if (!head) return;
      setPanelWorktreeHead((cur) =>
        acceptPanelWorktreeHead(cur, { head, epoch: turnEpoch, order }),
      );
    },
    [turnEpoch],
  );
  // B6: Always emit a fresh navigation request nonce — with `file` for file
  // chips and `file: undefined` for "Review changes →" (clearing prior highlight).
  const handleReviewChanges = useCallback((filePath?: string) => {
    setSidePanel("git");
    diffNavNonceRef.current += 1;
    setDiffNavRequest({
      file: filePath && filePath.trim() !== "" ? filePath.trim() : undefined,
      nonce: diffNavNonceRef.current,
    });
  }, []);
  const lastGitReviewNonceRef = useRef(0);
  useEffect(() => {
    if (
      !gitReviewRequest ||
      gitReviewRequest.threadId !== thread.id ||
      gitReviewRequest.nonce === lastGitReviewNonceRef.current
    ) {
      return;
    }
    lastGitReviewNonceRef.current = gitReviewRequest.nonce;
    handleReviewChanges(gitReviewRequest.file);
    onGitReviewHandled?.();
  }, [gitReviewRequest, thread.id, handleReviewChanges, onGitReviewHandled]);
  const [linkPrOpen, setLinkPrOpen] = useState(false);
  const [companionsOpen, setCompanionsOpen] = useState(false);
  const [forkOpen, setForkOpen] = useState(false);
  const [loopsOpen, setLoopsOpen] = useState(false);
  // The secondary actions (browser, repos, fork, loops, schedules) fold into
  // one quiet More ▾ menu so Git and PRs stay visible in the header.
  const [moreOpen, setMoreOpen] = useState(false);
  const [phoneAlertsOpen, setPhoneAlertsOpen] = useState(false);
  const [phoneInfoOpen, setPhoneInfoOpen] = useState(false);
  // Incremented by the More menu's "+ Delegate" item to pop the child-rail
  // delegate form open (the floating trigger folded into this menu).
  const [delegateSignal, setDelegateSignal] = useState(0);
  const moreRef = useRef<HTMLDivElement | null>(null);
  const phoneAlertsRef = useRef<HTMLDivElement | null>(null);
  const phoneInfoRef = useRef<HTMLDivElement | null>(null);
  // Command-bar (Ctrl+K) panel verbs: the App queues a "git"/"prs" request
  // while the palette is closed; ThreadView forwards it to its own setters.
  useEffect(() => {
    if (palettePanelRequest === null) return;
    if (palettePanelRequest === "git") {
      setSidePanel("git");
    } else {
      setLinkPrOpen(true);
    }
    onPalettePanelHandled();
  }, [palettePanelRequest, onPalettePanelHandled]);
  // Rail scheduled-task rows queue a "open the Schedules side panel" request
  // (keyed by nonce so repeated clicks on the same task re-fire).
  const lastSchedulesRequestNonce = useRef(0);
  useEffect(() => {
    if (
      schedulesPanelRequest === null ||
      schedulesPanelRequest.nonce === lastSchedulesRequestNonce.current
    ) {
      return;
    }
    lastSchedulesRequestNonce.current = schedulesPanelRequest.nonce;
    if (schedulesPanelRequest.projectId === project.id) {
      setSidePanel("schedules");
    }
    onSchedulesPanelHandled();
  }, [schedulesPanelRequest, project.id, onSchedulesPanelHandled]);
  useEffect(() => {
    if (!moreOpen && !phoneAlertsOpen && !phoneInfoOpen) return;
    const onKey = (ev: KeyboardEvent): void => {
      if (ev.key === "Escape") {
        setMoreOpen(false);
        setPhoneAlertsOpen(false);
        setPhoneInfoOpen(false);
      }
    };
    const onClick = (ev: MouseEvent): void => {
      const target = ev.target as Node;
      if (moreOpen && moreRef.current !== null && !moreRef.current.contains(target)) {
        setMoreOpen(false);
      }
      if (
        phoneAlertsOpen &&
        phoneAlertsRef.current !== null &&
        !phoneAlertsRef.current.contains(target)
      ) {
        setPhoneAlertsOpen(false);
      }
      if (
        phoneInfoOpen &&
        phoneInfoRef.current !== null &&
        !phoneInfoRef.current.contains(target)
      ) {
        setPhoneInfoOpen(false);
      }
    };
    document.addEventListener("keydown", onKey);
    document.addEventListener("mousedown", onClick);
    return () => {
      document.removeEventListener("keydown", onKey);
      document.removeEventListener("mousedown", onClick);
    };
  }, [moreOpen, phoneAlertsOpen, phoneInfoOpen]);
  useEffect(() => {
    if (!isPhone) {
      setPhoneAlertsOpen(false);
      setPhoneInfoOpen(false);
    }
  }, [isPhone]);
  const [loopSummary, setLoopSummary] =
    useState<ThreadLoopSummary>(EMPTY_LOOP_SUMMARY);
  const gitOpen = sidePanel === "git";
  const schedulesOpen = sidePanel === "schedules";
  const browserOpen = sidePanel === "browser";
  const [gitExpandState, setGitExpandState] = useState<DrawerExpandState>(
    INITIAL_DRAWER_EXPAND_STATE,
  );
  const gitExpanded = gitExpandState.expanded;
  const [gitDrawerWidth, setGitDrawerWidth] = useState<number>(() =>
    loadWorktreeDrawerWidth(),
  );
  const [gitResizing, setGitResizing] = useState(false);
  const gitWidthRef = useRef(gitDrawerWidth);
  gitWidthRef.current = gitDrawerWidth;
  useEffect(() => {
    if (!gitOpen) setGitExpandState(INITIAL_DRAWER_EXPAND_STATE);
  }, [gitOpen]);
  const handleAskCode = useCallback(
    (reference: string) => {
      onAskCode(thread.id, reference);
      setGitExpandState(INITIAL_DRAWER_EXPAND_STATE);
    },
    [onAskCode, thread.id],
  );
  const handleGitViewModeChange = useCallback((mode: "unified" | "split") => {
    setGitExpandState((cur) =>
      transitionDrawerForViewMode(
        cur,
        mode,
        gitWidthRef.current,
        typeof window !== "undefined" ? window.innerWidth : undefined,
      ),
    );
  }, []);
  const startGitDrawerResize = useCallback(
    (ev: React.PointerEvent<HTMLDivElement>) => {
      if (gitExpanded) return;
      ev.preventDefault();
      const startX = ev.clientX;
      const startWidth = gitWidthRef.current;
      setGitResizing(true);
      const onMove = (moveEv: PointerEvent) => {
        const delta = startX - moveEv.clientX;
        const next = clampWorktreeDrawerWidth(
          startWidth + delta,
          window.innerWidth,
        );
        gitWidthRef.current = next;
        setGitDrawerWidth(next);
      };
      const onUp = () => {
        setGitResizing(false);
        saveWorktreeDrawerWidth(gitWidthRef.current);
        window.removeEventListener("pointermove", onMove);
        window.removeEventListener("pointerup", onUp);
        window.removeEventListener("pointercancel", onUp);
      };
      window.addEventListener("pointermove", onMove);
      window.addEventListener("pointerup", onUp);
      window.addEventListener("pointercancel", onUp);
    },
    [gitExpanded],
  );
  const onGitResizeKeyDown = useCallback(
    (ev: React.KeyboardEvent<HTMLDivElement>) => {
      if (gitExpanded) return;
      if (ev.key === "ArrowLeft" || ev.key === "ArrowRight") {
        ev.preventDefault();
        const delta = ev.key === "ArrowLeft" ? 28 : -28;
        const next = clampWorktreeDrawerWidth(
          gitWidthRef.current + delta,
          typeof window !== "undefined" ? window.innerWidth : undefined,
        );
        gitWidthRef.current = next;
        setGitDrawerWidth(next);
        saveWorktreeDrawerWidth(next);
      } else if (ev.key === "Home") {
        ev.preventDefault();
        gitWidthRef.current = DEFAULT_WORKTREE_DRAWER_WIDTH;
        setGitDrawerWidth(DEFAULT_WORKTREE_DRAWER_WIDTH);
        saveWorktreeDrawerWidth(DEFAULT_WORKTREE_DRAWER_WIDTH);
      }
    },
    [gitExpanded],
  );
  const [surface, setSurface] = useState<SessionSurface | null>(
    () => (surfaceCache.get(thread.id) as SessionSurface | undefined) ?? null,
  );
  const [surfaceError, setSurfaceError] = useState<string | null>(null);
  useEffect(() => {
    const ac = new AbortController();
    const cached = surfaceCache.get(thread.id) as SessionSurface | undefined;
    setSurface(cached ?? null);
    setSurfaceError(null);
    api
      .threadSurface(thread.id, { signal: ac.signal })
      .then((s) => {
        if (ac.signal.aborted) return;
        surfaceCache.set(thread.id, s);
        setSurface(s);
      })
      .catch((e: unknown) => {
        if (!ac.signal.aborted && !isAbortError(e)) {
          setSurfaceError(e instanceof Error ? e.message : String(e));
        }
      });
    return () => {
      ac.abort();
    };
  }, [thread.id]);

  // Stage F: live steer segmentation. When a steer lands mid-turn, the
  // assistant text/tools produced before it are snapshotted as a completed
  // pre-steer segment; the live card renders that segment above Kit's steer
  // bubble (badge `steered`) and streams everything after below it.
  // The WS ring is owned by the App shell; ThreadView sees every accepted
  // frame through liveStore's frame-observer channel.
  const steerCheckpointsRef = useRef<SteerCheckpoint[]>([]);
  const steerLinesRef = useRef<string[]>([]);
  const [steerState, setSteerState] = useState<{
    checkpoints: SteerCheckpoint[];
    lines: string[];
  }>({ checkpoints: EMPTY_STEER_CHECKPOINTS, lines: EMPTY_STEER_LINES });
  useEffect(() => {
    steerCheckpointsRef.current = [];
    steerLinesRef.current = [];
    setSteerState({
      checkpoints: EMPTY_STEER_CHECKPOINTS,
      lines: EMPTY_STEER_LINES,
    });
    const onFrame = (tid: string, env: WsEnvelope): void => {
      if (tid !== thread.id) return;
      if (env.kind === "turn.steered") {
        // Snapshot AFTER the store applied the frame, so the transcript
        // still holds the pre-steer tail (turn.steered never clears it).
        const tr = liveStore.getTranscript(thread.id);
        steerCheckpointsRef.current = [
          ...steerCheckpointsRef.current,
          snapshotSteerCheckpoint(
            { text: tr.text, thought: tr.thought, tools: tr.tools },
            env.ts || new Date().toISOString(),
          ),
        ];
        const steerText = String(
          (env.payload as { text?: unknown } | null)?.text ?? "",
        );
        steerLinesRef.current =
          steerText !== ""
            ? [...steerLinesRef.current, steerText]
            : [...steerLinesRef.current, ""];
        setSteerState({
          checkpoints: steerCheckpointsRef.current,
          lines: steerLinesRef.current,
        });
      } else if (
        env.kind === "session_started" ||
        env.kind === "session_stopped"
      ) {
        // A new (or finished) session retires the previous steers; a
        // steer that lands before the session even starts is picked up
        // when the queue drains and the turn begins.
        steerCheckpointsRef.current = [];
        steerLinesRef.current = [];
        setSteerState({
          checkpoints: EMPTY_STEER_CHECKPOINTS,
          lines: EMPTY_STEER_LINES,
        });
      }
    };
    const unsubscribe = liveStore.subscribeFrames(onFrame);
    return () => {
      unsubscribe();
    };
  }, [thread.id, session?.id]);

  // Stage F: inline PR action confirm state, per PR chip (keyed by pr id).
  const [prActionState, setPrActionState] = useState<
    Record<string, PrActionUiState>
  >({});
  const [prActionNote, setPrActionNote] = useState("");
  const [prActionError, setPrActionError] = useState<string | null>(null);
  const flashPrActionError = useCallback((msg: string | null): void => {
    setPrActionError(msg);
  }, []);
  const execPrAction = useCallback(
    async (
      prId: string,
      kind: PrActionKind,
      note?: string,
      opts?: { merge_method?: "merge" | "squash" | "rebase"; delete_branch?: boolean },
    ): Promise<void> => {
      flashPrActionError(null);
      setPrActionState((m) => ({
        ...m,
        [prId]: { armed: null, busy: kind, note: "" },
      }));
      try {
        await onPullAction(prId, kind, note, opts);
      } catch (e) {
        flashPrActionError(e instanceof Error ? e.message : String(e));
      } finally {
        setPrActionState((m) => ({
          ...m,
          [prId]: settlePrAction(m[prId] ?? IDLE_PR_ACTION_STATE),
        }));
      }
    },
    [onPullAction, flashPrActionError],
  );
  const clickPrAction = useCallback(
    (prId: string, kind: PrActionKind): void => {
      const cur = prActionState[prId] ?? IDLE_PR_ACTION_STATE;
      const r = armOrExecute(cur, kind);
      if (r.execute) {
        void execPrAction(
          prId,
          kind,
          kind === "request_changes" ? prActionNote : undefined,
        );
      } else {
        setPrActionNote("");
        setPrActionState((m) => ({ ...m, [prId]: r.state }));
      }
    },
    [prActionState, execPrAction, prActionNote],
  );

  // The unified PR bar (ThreadPullsBar) owns its chip's action markup; the
  // confirm state machine lives here so the REST call and error row stay in
  // one place.
  const disarmPrActionById = useCallback((prId: string): void => {
    setPrActionState((m) => ({
      ...m,
      [prId]: disarmPrAction(m[prId] ?? IDLE_PR_ACTION_STATE),
    }));
    setPrActionNote("");
  }, []);
  const submitPrActionNote = useCallback(
    (prId: string, note: string): void => {
      // request_changes executes on the second click (or Enter in the note
      // input); the note rides along with that execution, not the arm click.
      void execPrAction(prId, "request_changes", note);
    },
    [execPrAction],
  );
  const mergePrAction = useCallback(
    (
      prId: string,
      opts: { merge_method: "merge" | "squash" | "rebase"; delete_branch: boolean },
    ): void => {
      // Second-click Merge: executes with the selected method + delete-branch.
      void execPrAction(prId, "merge", undefined, opts);
    },
    [execPrAction],
  );
  const getPrActionState = useCallback(
    (prId: string): PrActionUiState =>
      prActionState[prId] ?? IDLE_PR_ACTION_STATE,
    [prActionState],
  );
  const prActionHandlers = useMemo(
    () => ({
      onActionClick: clickPrAction,
      onActionDisarm: disarmPrActionById,
      onActionNoteSubmit: submitPrActionNote,
      onActionMerge: mergePrAction,
      getState: getPrActionState,
    }),
    [
      clickPrAction,
      disarmPrActionById,
      submitPrActionNote,
      mergePrAction,
      getPrActionState,
    ],
  );

  const previewTabCount = previewStatus?.tabs?.length ?? 0;
  useEffect(() => {
    setSidePanel(null);
    setLinkPrOpen(false);
    setCompanionsOpen(false);
    setForkOpen(false);
    setLoopsOpen(false);
    setMoreOpen(false);
    setPhoneAlertsOpen(false);
    setPhoneInfoOpen(false);
    setLoopSummary(EMPTY_LOOP_SUMMARY);
  }, [thread.id]);
  const prevTabCountRef = useRef(0);
  useEffect(() => {
    if (
      previewTabCount > 0 &&
      prevTabCountRef.current === 0 &&
      sidePanel === null
    ) {
      setSidePanel("browser");
    }
    prevTabCountRef.current = previewTabCount;
  }, [previewTabCount, sidePanel]);

  // Stick to the bottom while the operator is at the bottom; let go the
  // moment they scroll up to read, and offer the way back. The observer
  // catches every growth (streamed text, a tool line, a hydrated turn)
  // without each one having to remember to scroll.
  const scrollRef = useRef<HTMLDivElement>(null);
  const contentRef = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  const [awayFromBottom, setAwayFromBottom] = useState(false);
  const toBottom = useCallback((smooth: boolean): void => {
    const el = scrollRef.current;
    if (el === null) return;
    el.scrollTo({ top: el.scrollHeight, behavior: smooth ? "smooth" : "auto" });
  }, []);
  useLayoutEffect(() => {
    stick.current = true;
    setAwayFromBottom(false);
    toBottom(false);
  }, [thread.id, toBottom]);
  useEffect(() => {
    const content = contentRef.current;
    if (content === null || typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(() => {
      if (stick.current) toBottom(false);
    });
    ro.observe(content);
    return () => ro.disconnect();
  }, [toBottom]);
  const onScroll = (): void => {
    const el = scrollRef.current;
    if (el === null) return;
    const gap = el.scrollHeight - el.scrollTop - el.clientHeight;
    stick.current = gap < 48;
    setAwayFromBottom(gap > 160);
  };
  const handleDeleteArtifact = useCallback(
    (artifactId: string): void => {
      void onDeleteArtifact(thread.id, artifactId);
    },
    [onDeleteArtifact, thread.id],
  );

  // A send is the operator asking to see what happens next.
  const sendAndFollow = (
    text: string,
    attachments: MessageAttachment[],
    mode?: "steer" | "queue",
  ): Promise<boolean> => {
    stick.current = true;
    window.requestAnimationFrame(() => toBottom(false));
    return onSend(text, attachments, mode);
  };

  const runningTurn = msgs?.turns.find((t) => t.state === "running") ?? null;
  const hasTurns = (msgs?.turns.length ?? 0) > 0;
  const showLive = live?.hasRun === true || session !== null;
  const heldRecords = live?.heldRecords ?? EMPTY_DECISIONS;
  const pendingHeld = useMemo(
    () => heldRecords.filter((rec) => rec.status === "pending"),
    [heldRecords],
  );
  const pendingSecrets = useMemo(
    () => secretReqs.filter((rec) => rec.status === "pending"),
    [secretReqs],
  );
  const pendingQuestions = useMemo(
    () => userQuestions.filter((q) => q.status === "pending"),
    [userQuestions],
  );
  const watchingPrs = threadPulls.some((p) => p.watch_state === "watching");
  const readOnly = thread.worktree_path === "";
  const phoneAlerts = useMemo(() => {
    const items: Array<{
      key: "held" | "secrets" | "questions";
      attr: "data-head-held" | "data-head-secrets" | "data-head-questions";
      count: number;
      label: string;
      dockSelector: string;
    }> = [];
    if (pendingHeld.length > 0) {
      items.push({
        key: "held",
        attr: "data-head-held",
        count: pendingHeld.length,
        label: `${pendingHeld.length} awaiting you`,
        dockSelector: "[data-held-dock]",
      });
    }
    if (pendingSecrets.length > 0) {
      items.push({
        key: "secrets",
        attr: "data-head-secrets",
        count: pendingSecrets.length,
        label: `${pendingSecrets.length} secret needed`,
        dockSelector: "[data-secret-dock]",
      });
    }
    if (pendingQuestions.length > 0) {
      items.push({
        key: "questions",
        attr: "data-head-questions",
        count: pendingQuestions.length,
        label: `${pendingQuestions.length} ${pendingQuestions.length === 1 ? "question" : "questions"}`,
        dockSelector: "[data-question-dock]",
      });
    }
    return items;
  }, [pendingHeld.length, pendingSecrets.length, pendingQuestions.length]);
  const totalPhoneAlerts =
    pendingHeld.length + pendingSecrets.length + pendingQuestions.length;
  const scrollToDock = (selector: string): void => {
    if (typeof document === "undefined") return;
    document
      .querySelector(selector)
      ?.scrollIntoView({ behavior: "smooth", block: "nearest" });
  };

  return (
    <div className={"thread-screen" + (sidePanel !== null ? " git-open" : "")}>
      <div className="thread-head">
        <button
          type="button"
          className="icon-btn mobile-only"
          aria-label="open projects"
          onClick={onOpenRail}
        >
          <MenuIcon />
        </button>
        <div className="thread-heading">
          <div
            className="crumb"
            data-composer-repo
            title={
              project.git_remote_url
                ? `${project.path} (${project.git_remote_url})`
                : project.path
            }
          >
            <FolderIcon />
            {projectDisplayName(project)}
          </div>
          {backToMainId && (
            <button
              type="button"
              className="btn-mini back-to-main-btn"
              data-back-to-main
              title={`Back to main stream: ${backToMainTitle}`}
              onClick={() => onSelectThread(backToMainId)}
            >
              ← Main
            </button>
          )}
          <ThreadTitle
            title={threadDisplayTitle(thread)}
            editable={thread.archived_at === null}
            onRename={(title) => onPatch({ title })}
          />
        </div>
         <div className="head-actions" data-head-actions>
           <TrustLeasePill
             threadId={thread.id}
             leases={leases}
             onRevoke={(_tid, leaseId) => onRevokeLease(leaseId)}
           />
           {!isPhone ? (
             <>
               {running && pendingHeld.length === 0 && (
                 <span className="head-status" data-head-running>
                   <span className="dot dot-live" aria-hidden />
                   working
                 </span>
               )}
               {pendingHeld.length > 0 && (
                 <span className="pill pill-stopping" data-head-held>
                   {pendingHeld.length} awaiting you
                 </span>
               )}
               {pendingSecrets.length > 0 && (
                 <span className="pill pill-stopping" data-head-secrets>
                   {pendingSecrets.length} secret needed
                 </span>
               )}
               {pendingQuestions.length > 0 && (
                 <span className="pill pill-stopping" data-head-questions>
                   {pendingQuestions.length}{" "}
                   {pendingQuestions.length === 1 ? "question" : "questions"}
                 </span>
               )}
             </>
           ) : phoneAlerts.length >= 2 || (phoneAlerts.length === 1 && running) ? (
             <div className="head-alerts-wrap" ref={phoneAlertsRef}>
               <button
                 type="button"
                 className="pill pill-stopping head-alerts-btn"
                 data-head-alerts
                 aria-haspopup="menu"
                 aria-expanded={phoneAlertsOpen}
                 title={phoneAlerts.map((a) => a.label).join(" · ")}
                 onClick={() => {
                   setMoreOpen(false);
                   setPhoneInfoOpen(false);
                   setPhoneAlertsOpen((o) => !o);
                 }}
               >
                 {running && <span className="dot dot-live" aria-hidden />}
                 <span>
                   {totalPhoneAlerts}{" "}
                   {totalPhoneAlerts === 1 ? "alert" : "alerts"}
                 </span>
               </button>
               {phoneAlertsOpen && (
                 <div
                   className="head-alerts-pop"
                   role="menu"
                   data-head-alerts-pop
                 >
                   {running && (
                     <div className="head-alerts-status" data-head-running>
                       <span className="dot dot-live" aria-hidden />
                       <span>working</span>
                     </div>
                   )}
                   {phoneAlerts.map((item) => (
                     <button
                       key={item.key}
                       type="button"
                       role="menuitem"
                       className="head-more-item"
                       onClick={() => {
                         setPhoneAlertsOpen(false);
                         scrollToDock(item.dockSelector);
                       }}
                     >
                       <span className="dot dot-wait" aria-hidden />
                       <span>{item.label}</span>
                     </button>
                   ))}
                 </div>
               )}
             </div>
           ) : phoneAlerts.length === 1 ? (
             <button
               type="button"
               className="pill pill-stopping head-alerts-btn"
               data-head-held={phoneAlerts[0].key === "held" ? "" : undefined}
               data-head-secrets={
                 phoneAlerts[0].key === "secrets" ? "" : undefined
               }
               data-head-questions={
                 phoneAlerts[0].key === "questions" ? "" : undefined
               }
               title={phoneAlerts[0].label}
               onClick={() => scrollToDock(phoneAlerts[0].dockSelector)}
             >
               {phoneAlerts[0].label}
             </button>
           ) : running ? (
             <span className="head-status" data-head-running>
               <span className="dot dot-live" aria-hidden />
               working
             </span>
           ) : null}
           {/* Antigravity live quota (Wave 2B Deliverable 1): quiet background
               poller; the server caches for 60s, so remounts on thread switch
               are cheap. Renders null when the harness is unavailable. */}
           <AntigravityQuota fetchUsage={api.antigravityUsage} />
           <ThreadInfoPop surface={surface} error={surfaceError} />
           {canAutotile && onToggleAutotile && (
             <button
               type="button"
               className="btn btn-quiet"
               data-autotile-toggle
               aria-pressed={false}
               title="Tile threads side-by-side (Autotile grid)"
               onClick={onToggleAutotile}
             >
               <AutotileGridIcon />
               <span>Tile</span>
             </button>
           )}
           <button
             type="button"
             className={"btn btn-quiet" + (linkPrOpen ? " active" : "")}
             data-pr-link-toggle
             data-pr-count={threadPulls.length}
             aria-pressed={linkPrOpen}
             title="Link or watch pull requests on this thread"
             onClick={() => setLinkPrOpen((o) => !o)}
           >
             {watchingPrs && <span className="dot dot-live" aria-hidden />}
             <span>
               PRs{threadPulls.length > 0 ? ` (${threadPulls.length})` : ""}
             </span>
           </button>
           <button
             type="button"
             className={"btn btn-quiet" + (gitOpen ? " active" : "")}
             data-git-toggle
             aria-pressed={gitOpen}
             title="worktree, diff, commit, and merge"
             onClick={() =>
               setSidePanel((cur) => (cur === "git" ? null : "git"))
             }
           >
             <BranchIcon />
             <span className="btn-label">Git</span>
           </button>
           <div className="head-more" ref={moreRef}>
             <button
               type="button"
               className={"btn btn-quiet" + (moreOpen ? " active" : "")}
               data-more-toggle
               aria-label={isPhone ? "More" : undefined}
               aria-haspopup="menu"
               aria-expanded={moreOpen}
               title="Browser, Repos, Fork, Loops, Schedules"
               onClick={() => {
                 setPhoneAlertsOpen(false);
                 setPhoneInfoOpen(false);
                 setMoreOpen((o) => !o);
               }}
             >
               {isPhone ? (
                 <EllipsisIcon />
               ) : (
                 <span className="btn-label">More ▾</span>
               )}
             </button>
             {moreOpen && (
                <div className="head-more-menu" role="menu" data-more-menu>
                  {/* Phone declutter: the PRs toggle hides from the head row
                      when nothing is linked, so the menu keeps Link/Watch PRs
                      reachable strictly on phones (desktop keeps its header button). */}
                  {isPhone && threadPulls.length === 0 && (
                    <button
                      type="button"
                      role="menuitem"
                      className={"head-more-item" + (linkPrOpen ? " active" : "")}
                      data-more-pr-link-toggle
                      data-pr-count={threadPulls.length}
                      aria-pressed={linkPrOpen}
                      title="Link or watch pull requests on this thread"
                      onClick={() => {
                        setLinkPrOpen(true);
                        setMoreOpen(false);
                      }}
                    >
                      <span>PRs</span>
                    </button>
                  )}
                  {isPhone && (
                    <button
                      type="button"
                      role="menuitem"
                      className={
                        "head-more-item" + (phoneInfoOpen ? " active" : "")
                      }
                      data-more-thread-info-toggle
                      aria-expanded={phoneInfoOpen}
                      title="This thread's model, branch, and session surface"
                      onClick={() => {
                        setPhoneInfoOpen((o) => !o);
                        setMoreOpen(false);
                      }}
                    >
                      <span>Thread info</span>
                    </button>
                  )}
                  <button
                    type="button"
                    role="menuitem"
                    className={"head-more-item" + (browserOpen ? " active" : "")}
                    data-browser-toggle
                   aria-pressed={browserOpen}
                   title="Collaborative inline browser shared with the agent"
                   onClick={() => {
                     setSidePanel((cur) =>
                       cur === "browser" ? null : "browser",
                     );
                     setMoreOpen(false);
                   }}
                 >
                   {previewTabCount > 0 && (
                     <span className="dot dot-live" aria-hidden />
                   )}
                   <span>
                     Browser
                     {previewTabCount > 0 ? ` (${previewTabCount})` : ""}
                   </span>
                 </button>
                 <button
                   type="button"
                   role="menuitem"
                   className={
                     "head-more-item" + (companionsOpen ? " active" : "")
                   }
                   data-companions-toggle
                   aria-pressed={companionsOpen}
                   title="Attach linked companion repositories with per-thread worktrees"
                   onClick={() => {
                     setCompanionsOpen((o) => !o);
                     setMoreOpen(false);
                   }}
                 >
                   {(thread.companions?.length ?? 0) > 0 && (
                     <span className="dot dot-good" aria-hidden />
                   )}
                   <span>
                     Repos
                     {(thread.companions?.length ?? 0) > 0
                       ? ` (${thread.companions!.length})`
                       : ""}
                   </span>
                 </button>
                 <button
                   type="button"
                   role="menuitem"
                   className={"head-more-item" + (forkOpen ? " active" : "")}
                   data-fork-toggle
                   aria-pressed={forkOpen}
                   title="Fork this thread into a new isolated worktree"
                   onClick={() => {
                     setForkOpen((o) => !o);
                     setMoreOpen(false);
                   }}
                 >
                   <span>Fork</span>
                 </button>
                 <button
                   type="button"
                   role="menuitem"
                   className={"head-more-item" + (loopsOpen ? " active" : "")}
                   data-loops-toggle
                   data-loops-active={loopSummary.active ? "true" : "false"}
                   aria-pressed={loopsOpen}
                   title={
                     loopSummary.active
                       ? `Bounded loops — ${loopSummary.activeStatus ?? "running"} (${loopSummary.activeIteration}/${loopSummary.activeMaxIterations})`
                       : "Bounded verification, review, and queue-drain loops on this thread"
                   }
                   onClick={() => {
                     setLoopsOpen((o) => !o);
                     setMoreOpen(false);
                   }}
                 >
                   {loopSummary.active && (
                     <span className="dot dot-live" aria-hidden />
                   )}
                   <span>
                     Loops
                     {loopSummary.total > 0 ? ` (${loopSummary.total})` : ""}
                   </span>
                 </button>
                 <button
                   type="button"
                   role="menuitem"
                   className={
                     "head-more-item" + (schedulesOpen ? " active" : "")
                   }
                   data-schedules-toggle
                   aria-pressed={schedulesOpen}
                   title="Recurring timers and incoming webhooks for this project"
                   onClick={() => {
                     setSidePanel((cur) =>
                       cur === "schedules" ? null : "schedules",
                     );
                     setMoreOpen(false);
                   }}
                 >
                   <span>
                     Schedules
                     {scheduledTasks.length > 0
                       ? ` (${scheduledTasks.length})`
                       : ""}
                   </span>
                 </button>
                 {!readOnly &&
                   !thread.parent_thread_id &&
                   !thread.archived_at && (
                     <button
                       type="button"
                       role="menuitem"
                       className="head-more-item"
                       data-delegate-toggle
                       aria-expanded={false}
                       title="Delegate a task to a child worktree"
                        onClick={() => {
                          setDelegateSignal((n) => n + 1);
                          setMoreOpen(false);
                        }}
                     >
                       <span>+ Delegate</span>
                     </button>
                   )}
               </div>
             )}
           </div>
         </div>
         {isPhone && phoneInfoOpen && (
           <div
             className="head-info-pop head-info-pop-phone"
             role="dialog"
             aria-label="Thread info"
             data-session-surface
             ref={phoneInfoRef}
           >
             <div className="head-info-pop-head">
               <span className="mono">{projectDisplayName(project)}</span>
               <button
                 type="button"
                 className="btn-mini btn-mini-ghost"
                 aria-label="Close thread info"
                 onClick={() => setPhoneInfoOpen(false)}
               >
                 Done
               </button>
             </div>
             <div className="chip mono">
               {harnessName(thread.harness_id, harnesses)}
               {thread.model_override ? ` · ${thread.model_override}` : ""}
             </div>
             {thread.branch && (
               <div className="chip mono">{thread.branch}</div>
             )}
             {surfaceError === null && surface !== null && (
               <SessionSurfaceChips surface={surface} />
             )}
           </div>
         )}
       </div>

      <ThreadCompanionsBar
        thread={thread}
        project={project}
        allProjects={allProjects}
        running={running}
        manageOpen={companionsOpen}
        onCloseManage={() => setCompanionsOpen(false)}
        onChanged={onRefreshCompanions}
        onError={onError}
      />

      <ThreadLoopsBar
        threadId={thread.id}
        refreshTick={loopRefreshTick}
        packLoopPresets={surface?.pack_loop_presets ?? EMPTY_PACK_LOOP_PRESETS}
        open={loopsOpen}
        onSummaryChange={setLoopSummary}
      />

      <ThreadPullsBar
        pulls={threadPulls}
        viewerLogin={prViewerLogin ?? ""}
        linkOpen={linkPrOpen}
        onCloseLink={() => setLinkPrOpen(false)}
        onLink={onLinkPull}
        onUnlink={onUnlinkPull}
        onWatch={onWatchPull}
        onUnwatch={onUnwatchPull}
        onPullAction={onPullAction}
        prActionError={prActionError}
        onDismissActionError={() => flashPrActionError(null)}
        actionHandlers={prActionHandlers}
      />

      <ThreadSendsBar sends={threadSends} onOpenThread={onSelectThread} />
      <ThreadForkBar
        thread={thread}
        forkOpen={forkOpen}
        onCloseFork={() => setForkOpen(false)}
        onFork={onFork}
        onMergeBack={onMergeBack}
        onOpenThread={onSelectThread}
        onError={onError}
      />

      <div className={"thread-body" + (gitOpen && gitExpanded ? " git-expanded" : "")}>
        <div className="thread-stage">
          <div className="thread-main">
            <div className="thread-scroll" ref={scrollRef} onScroll={onScroll}>
              <div className="thread-column" ref={contentRef}>
                {msgs !== null && !hasTurns && !showLive && (
                  <ThreadIntro
                    thread={thread}
                    readOnly={readOnly}
                    harnessLabel={harnessName(thread.harness_id, harnesses)}
                  />
                )}

                {/* The durable transcript is the conversation (Task 9.5): turns
                  in order, tool lines rebuilt from the durable event log,
                  markdown for assistant text. A reload renders from exactly
                  this. */}
                <ConversationView
                  threadId={thread.id}
                  msgs={msgs}
                  artifacts={artifacts}
                  harnesses={harnesses}
                  // Steer dedupe: while the live card shows steer lines, the
                  // running turn's persisted steer rows are suppressed there.
                  // EMPTY_STEER_LINES is a stable constant so memo doesn't churn.
                  liveSteerLines={showLive ? steerState.lines : EMPTY_STEER_LINES}
                  currentWorktreeHead={currentWorktreeHead}
                  reviewDrawerOpen={gitOpen}
                  onReviewChanges={handleReviewChanges}
                  onDeleteArtifact={handleDeleteArtifact}
                />

                {/* The live tail: only the running turn streams here; on the
                  terminal frame the turn retires into the durable view
                  above. */}
                {showLive && (
                  <LiveTranscript
                    threadId={thread.id}
                    running={running}
                    startedAt={runningTurn?.started_at ?? null}
                    resetKey={session?.id ?? live?.stoppedSessionId ?? ""}
                    reconnected={live?.reconnected === true}
                    steerCheckpoints={steerState.checkpoints}
                    steerLines={steerState.lines}
                    currentWorktreeHead={currentWorktreeHead}
                    reviewDrawerOpen={gitOpen}
                    onReviewChanges={handleReviewChanges}
                    onDecide={onDecide}
                    onError={onError}
                  />
                )}
              </div>
            </div>

            <div className="thread-dock">
              {awayFromBottom && (
                <button
                  type="button"
                  className="jump-latest"
                  data-jump-latest
                  onClick={() => {
                    stick.current = true;
                    toBottom(true);
                  }}
                >
                  <ArrowDownIcon />
                  latest
                </button>
              )}
              {pendingHeld.length > 0 && (
                <div className="held-dock" data-held-dock>
                  {pendingHeld.map((rec) => (
                    <HeldCardView
                      key={rec.id}
                      rec={rec}
                      onDecide={onDecide}
                      onError={onError}
                    />
                  ))}
                </div>
              )}
              {pendingSecrets.length > 0 && (
                <div className="held-dock secret-dock" data-secret-dock>
                  {pendingSecrets.map((req) => (
                    <SecretRequestCard
                      key={req.id}
                      req={req}
                      onSubmit={onSubmitSecret}
                      onCancel={onCancelSecret}
                      onError={onError}
                    />
                  ))}
                </div>
              )}
              {pendingQuestions.length > 0 && (
                <div className="held-dock question-dock" data-question-dock>
                  {pendingQuestions.map((q) => (
                    <QuestionCard
                      key={q.id}
                      question={q}
                      onRespond={onRespondQuestion}
                      onCancel={onCancelQuestion}
                      onError={onError}
                    />
                  ))}
                </div>
              )}

              {thread.archived_at !== null && (
                <div className="dock-note" data-thread-archived>
                  <span>This thread is archived.</span>
                  {project.archived_at ? (
                    <span> Restore its project to keep going.</span>
                  ) : (
                    <button
                      type="button"
                      className="btn btn-quiet"
                      data-restore-current
                      onClick={onRestore}
                    >
                      <RestoreIcon />
                      Restore
                    </button>
                  )}
                </div>
              )}

              {thread.archived_at === null &&
                !readOnly &&
                approvedDesignArtifact && (
                  <div
                    className="dock-note"
                    data-approved-design={approvedDesignArtifact.id}
                  >
                    <span className="chip chip-ev">Approved mockup</span>
                    <span className="meta">{approvedDesignArtifact.title}</span>
                    <button
                      type="button"
                      className="btn-mini"
                      onClick={() => {
                        void onSend(
                          `Approved visual design: "${approvedDesignArtifact.title}" (artifact \`${approvedDesignArtifact.id}\`). Implement matching this mockup.`,
                          [],
                        );
                        onClearApprovedDesign?.();
                      }}
                    >
                      Send to Swarm
                    </button>
                    <button
                      type="button"
                      className="icon-btn"
                      aria-label="dismiss approved mockup"
                      onClick={() => onClearApprovedDesign?.()}
                    >
                      <CloseIcon />
                    </button>
                  </div>
                )}

              {thread.archived_at === null &&
                (readOnly ? (
                  <div className="dock-note">
                    Read-only project: there is no worktree, so turns are
                    unavailable.
                  </div>
                ) : (
                  <Composer
                    key={thread.id}
                    thread={thread}
                    project={project}
                    endpoints={endpoints}
                    harnesses={harnesses}
                    harnessLocked={hasTurns}
                    running={session !== null}
                    queued={queued}
                    packSkills={surface?.pack_skills ?? EMPTY_PACK_SKILLS}
                    onEditQueue={onEditQueue}
                    onCancelQueue={onCancelQueue}
                    onReorderQueue={onReorderQueue}
                    onPromoteQueue={onPromoteQueue}
                    onSend={sendAndFollow}
                    onPatch={onPatch}
                    onRefreshProbe={onRefreshProbe}
                    onConnect={onConnect}
                    onError={onError}
                    onStop={() => session !== null && onStop(session.id)}
                    voiceAutoSpeak={voiceAutoSpeak}
                    onToggleVoiceAutoSpeak={onToggleVoiceAutoSpeak}
                    voiceSummarize={voiceSummarize}
                    onToggleVoiceSummarize={onToggleVoiceSummarize}
                    voiceSpeaking={voiceSpeaking}
                    onStopVoiceSpeaking={onStopVoiceSpeaking}
                    voice={voice}
                    voices={voices}
                    onChangeVoice={onChangeVoice}
                    insertRequest={
                      composerInsert?.threadId === thread.id
                        ? composerInsert
                        : null
                    }
                    onConsumeInsert={onConsumeComposerInsert}
                  />
                ))}
            </div>
          </div>

          <ChildTasksBar
            key={swarmParentId}
            tasks={childTasks}
            activeThreadId={thread.id}
            parentThreadId={swarmParentId}
            parentThreadTitle={swarmParentTitle}
            childTitlesById={childTitlesById}
            squadRoles={surface?.pack_squad_roles ?? EMPTY_PACK_SQUAD_ROLES}
            parentRunning={swarmParentRunning}
            readOnly={readOnly}
            onOpenThread={onSelectThread}
            onCancelTask={onCancelChildTask}
            onDelegateTask={
              !readOnly && !thread.parent_thread_id && !thread.archived_at
                ? onDelegateChildTask
                : undefined
            }
            openDelegateSignal={delegateSignal}
          />
        </div>

        {/* The git panel (Task 9.7): quick git on the thread's worktree —
            the worktree path (and the OS folder, desktop only), the two
            operator-clicked merges, and the diff surface. Not an IDE: there
            is no editor here, and the click on a merge is the decision (the
            server never asks twice and never auto-resolves a conflict). It
            sits beside the conversation so the diff and the chat read
            together. */}
        {gitOpen && (
          <aside
            className={
              "git-side git-review-drawer" +
              (gitExpanded ? " git-side-expanded" : "") +
              (gitResizing ? " git-side-resizing" : "")
            }
            data-git-side
            data-git-expanded={gitExpanded ? "true" : "false"}
            style={gitExpanded ? undefined : { width: `${gitDrawerWidth}px` }}
          >
            {!gitExpanded && (
              <div
                className="git-resize-handle"
                role="separator"
                aria-orientation="vertical"
                aria-label="Resize worktree review drawer"
                aria-valuenow={gitDrawerWidth}
                tabIndex={0}
                data-git-resize-handle
                title="Drag to resize review drawer (double-click to reset)"
                onPointerDown={startGitDrawerResize}
                onKeyDown={onGitResizeKeyDown}
                onDoubleClick={() => {
                  gitWidthRef.current = DEFAULT_WORKTREE_DRAWER_WIDTH;
                  setGitDrawerWidth(DEFAULT_WORKTREE_DRAWER_WIDTH);
                  saveWorktreeDrawerWidth(DEFAULT_WORKTREE_DRAWER_WIDTH);
                }}
              />
            )}
            <Suspense fallback={<div className="loading-pane">Loading…</div>}>
              <GitPanel
                thread={thread}
                liveNonce={`${
                  live !== undefined &&
                  live.hasRun === true &&
                  live.stoppedSessionId !== null
                    ? live.stoppedSessionId
                    : "live"
                }:${msgs?.turns.length ?? 0}:${msgs?.worktree_head ?? ""}:${gitRefreshTick}`}
                expanded={gitExpanded}
                navRequest={diffNavRequest}
                onToggleExpand={() => setGitExpandState(toggleManualDrawerExpand)}
                onViewModeChange={handleGitViewModeChange}
                onClose={() => setSidePanel(null)}
                onAskCode={
                  thread.archived_at === null && !readOnly
                    ? handleAskCode
                    : undefined
                }
                onWorkspaceChanged={onRefreshThreads}
                onWorktreeHeadChange={handlePanelWorktreeHeadChange}
                onError={onError}
              />
            </Suspense>
          </aside>
        )}
        {schedulesOpen && (
          <aside className="git-side schedules-side" data-schedules-side>
            <div className="git-side-head">
              <span className="git-side-title">
                <span>Schedules</span>
                <span className="meta">· {projectDisplayName(project)}</span>
              </span>
              <button
                type="button"
                className="icon-btn"
                aria-label="close schedules panel"
                onClick={() => setSidePanel(null)}
              >
                <CloseIcon />
              </button>
            </div>
            <Suspense fallback={<div className="loading-pane">Loading…</div>}>
              <SchedulesPanel
                project={project}
                currentThread={thread}
                tasks={scheduledTasks}
                onRefresh={onRefreshSchedules}
                onOpenThread={onSelectThread}
                onError={onError}
              />
            </Suspense>
          </aside>
        )}
        {browserOpen && (
          <aside className="git-side preview-side" data-browser-side>
            <div className="git-side-head">
              <span className="git-side-title">
                <span>Browser</span>
                <span className="meta">
                  · {previewTabCount} {previewTabCount === 1 ? "tab" : "tabs"}
                </span>
              </span>
              <button
                type="button"
                className="icon-btn"
                aria-label="close browser panel"
                onClick={() => setSidePanel(null)}
              >
                <CloseIcon />
              </button>
            </div>
            <Suspense fallback={<div className="loading-pane">Loading…</div>}>
              <PreviewPanel
                threadId={thread.id}
                status={previewStatus}
                onStatusChange={onPreviewStatusChange}
                onError={onError}
              />
            </Suspense>
          </aside>
        )}
      </div>
    </div>
  );
}

// The thread's name in the header. Click (or Enter on it) to rename;
// Enter saves, Escape or an unchanged/empty name leaves it as it was.
function ThreadTitle({
  title,
  editable,
  onRename,
}: {
  title: string;
  editable: boolean;
  onRename: (title: string) => void;
}) {
  const [draft, setDraft] = useState<string | null>(null);
  useEffect(() => {
    setDraft(null);
  }, [title]);
  if (draft !== null) {
    const commit = (): void => {
      const t = draft.trim();
      setDraft(null);
      if (t !== "" && t !== title) onRename(t);
    };
    return (
      <input
        className="title-input"
        data-title-input
        aria-label="thread name"
        autoFocus
        maxLength={120}
        value={draft}
        onFocus={(ev) => ev.currentTarget.select()}
        onChange={(ev) => setDraft(ev.target.value)}
        onBlur={commit}
        onKeyDown={(ev) => {
          if (ev.key === "Enter") {
            ev.preventDefault();
            commit();
          } else if (ev.key === "Escape") {
            ev.preventDefault();
            setDraft(null);
          }
        }}
      />
    );
  }
  return (
    <h1
      className={"view-title" + (editable ? " renamable" : "")}
      title={editable ? `${title} — click to rename` : title}
      data-thread-title
      {...(editable
        ? {
            role: "button",
            tabIndex: 0,
            onClick: () => setDraft(title),
            onKeyDown: (ev: React.KeyboardEvent) => {
              if (ev.key === "Enter" || ev.key === "F2") {
                ev.preventDefault();
                setDraft(title);
              }
            },
          }
        : {})}
    >
      {title}
    </h1>
  );
}

function ThreadForkBar({
  thread,
  forkOpen,
  onCloseFork,
  onFork,
  onMergeBack,
  onOpenThread,
  onError,
}: {
  thread: Thread;
  forkOpen: boolean;
  onCloseFork: () => void;
  onFork: (body: { title?: string; message?: string }) => Promise<void>;
  onMergeBack: (body: {
    summary?: string;
    archive_source?: boolean;
  }) => Promise<void>;
  onOpenThread: (threadId: string) => void;
  onError: (msg: string) => void;
}) {
  const [title, setTitle] = useState("");
  const [firstPrompt, setFirstPrompt] = useState("");
  const [forkBusy, setForkBusy] = useState(false);
  const [mergeOpen, setMergeOpen] = useState(false);
  const [summary, setSummary] = useState("");
  const [archiveSource, setArchiveSource] = useState(false);
  const [mergeBusy, setMergeBusy] = useState(false);

  const hasLineage = Boolean(
    thread.forked_from_thread_id || thread.merged_into_thread_id,
  );
  if (!forkOpen && !hasLineage) {
    return null;
  }

  const submitFork = async (): Promise<void> => {
    setForkBusy(true);
    try {
      await onFork({
        ...(title.trim() ? { title: title.trim() } : {}),
        ...(firstPrompt.trim() ? { message: firstPrompt.trim() } : {}),
      });
      setTitle("");
      setFirstPrompt("");
      onCloseFork();
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setForkBusy(false);
    }
  };

  const submitMergeBack = async (): Promise<void> => {
    setMergeBusy(true);
    try {
      await onMergeBack({
        ...(summary.trim() ? { summary: summary.trim() } : {}),
        archive_source: archiveSource,
      });
      setSummary("");
      setMergeOpen(false);
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setMergeBusy(false);
    }
  };

  return (
    <div className="fork-bar" data-fork-bar>
      {hasLineage && (
        <div className="fork-bar-row" data-fork-lineage>
          {thread.forked_from_thread_id && (
            <button
              type="button"
              className="chip"
              data-fork-parent-link
              onClick={() => onOpenThread(thread.forked_from_thread_id!)}
            >
              forked from {thread.forked_from_thread_id}
            </button>
          )}
          {thread.merged_into_thread_id ? (
            <button
              type="button"
              className="chip"
              data-fork-merged-badge
              onClick={() => onOpenThread(thread.merged_into_thread_id!)}
            >
              merged into {thread.merged_into_thread_id}
            </button>
          ) : (
            thread.forked_from_thread_id && (
              <button
                type="button"
                className="btn btn-quiet"
                data-merge-back-toggle
                onClick={() => setMergeOpen((o) => !o)}
              >
                {mergeOpen ? "Cancel merge-back" : "Merge back to parent"}
              </button>
            )
          )}
        </div>
      )}

      {forkOpen && (
        <div className="fork-form" data-fork-form>
          <input
            type="text"
            placeholder={`Fork: ${threadDisplayTitle(thread)}`}
            value={title}
            data-fork-title
            onChange={(ev) => setTitle(ev.target.value)}
          />
          <input
            type="text"
            placeholder="Optional first prompt for the fork…"
            value={firstPrompt}
            data-fork-prompt
            onChange={(ev) => setFirstPrompt(ev.target.value)}
          />
          <button
            type="button"
            className="btn btn-primary"
            disabled={forkBusy}
            data-fork-submit
            onClick={() => void submitFork()}
          >
            {forkBusy ? "Forking…" : "Create fork"}
          </button>
        </div>
      )}

      {mergeOpen && (
        <div className="fork-form" data-merge-back-form>
          <textarea
            rows={2}
            placeholder="Summary to merge back (leave empty to use latest assistant reply)…"
            value={summary}
            data-merge-back-summary
            onChange={(ev) => setSummary(ev.target.value)}
          />
          <label className="ws-check-row">
            <input
              type="checkbox"
              checked={archiveSource}
              data-merge-back-archive
              onChange={(ev) => setArchiveSource(ev.target.checked)}
            />
            archive fork after merge
          </label>
          <button
            type="button"
            className="btn btn-primary"
            disabled={mergeBusy}
            data-merge-back-submit
            onClick={() => void submitMergeBack()}
          >
            {mergeBusy ? "Merging…" : "Merge back"}
          </button>
        </div>
      )}
    </div>
  );
}

export function ThreadIntro({
  thread,
  readOnly,
  harnessLabel,
}: {
  thread: Thread;
  readOnly: boolean;
  harnessLabel: string;
}) {
  const access = thread.access_mode ?? "standard";
  const modeSummary = formatSessionModeSummary(access);
  const plugin = (thread.harness_id ?? "native") !== "native";
  const wsMeta = workspaceOwnershipInfo(thread);
  const shared = thread.shared_workspace_threads ?? 0;
  const isInternalBranch = Boolean(thread.branch && thread.branch.startsWith("wb/"));
  // Composer already displays "Isolated worktree · based on <base>" right below
  // the empty state, so avoid duplicating that row (and never show raw wb/...
  // slugs). Keep the row only for shared/root warnings or custom user branches.
  const showWorkspaceRow =
    thread.workspace_ownership === "root" ||
    shared > 1 ||
    (Boolean(thread.branch) && !isInternalBranch);
  return (
    <div className="thread-intro" data-thread-intro>
      <div className="intro-mark">
        <Tomte mood="asleep" size={112} />
      </div>
      <div className="intro-title">
        {readOnly
          ? "This project is read-only"
          : "What should the agent work on?"}
      </div>
      {!readOnly && (
        <dl className="intro-facts">
          {showWorkspaceRow && (
            <div>
              <dt>workspace</dt>
              <dd className="ws-fact-row">
                {thread.branch && !isInternalBranch && (
                  <span className="mono">{thread.branch}</span>
                )}
                <span
                  className={`ws-pill ws-pill-${wsMeta.tone}`}
                  data-workspace-ownership={thread.workspace_ownership ?? "owned"}
                >
                  {wsMeta.label}
                </span>
                {shared > 1 && (
                  <span className="ws-pill ws-pill-warn" data-workspace-shared>
                    shared ({shared})
                  </span>
                )}
              </dd>
            </div>
          )}
          <div>
            <dt>access</dt>
            <dd data-intro-access>
              {modeSummary.label}
              {modeSummary.hint !== "" && (
                <span className="intro-hint"> — {modeSummary.hint}</span>
              )}
            </dd>
          </div>
          {plugin && (
            <div>
              <dt>harness</dt>
              <dd data-intro-harness>{harnessLabel}</dd>
            </div>
          )}
          {(thread.companions?.length ?? 0) > 0 && (
            <div>
              <dt>companions</dt>
              <dd className="ws-fact-row" data-intro-companions>
                {thread.companions!.map((c) => (
                  <span
                    key={c.companion_project_id}
                    className="ws-pill ws-pill-good mono"
                    title={`${c.worktree_path} (${c.branch})`}
                  >
                    {c.name} ({c.access})
                  </span>
                ))}
              </dd>
            </div>
          )}
        </dl>
      )}
      {!readOnly && (
        <div className="intro-keys">
          <kbd>Enter</kbd> send <span aria-hidden>·</span> <kbd>Shift</kbd>+
          <kbd>Enter</kbd> newline
          <span aria-hidden>·</span> drop files to attach
        </div>
      )}
    </div>
  );
}

function SessionSurfaceChips({ surface }: { surface: SessionSurface }) {
  const builtinTools = surface.builtin_mcp_tools ?? [];
  const packSkills = surface.pack_skills ?? [];
  return (
    <>
      {builtinTools.length > 0 && (
        <div
          className="chip mono"
          data-builtin-mcp-chip
          title={builtinTools.join(", ")}
        >
          workbench MCP · {builtinTools.length} tools
        </div>
      )}
      {surface.skills.map((s) => (
        <div
          className="chip"
          key={`${s.scope}/${s.name}`}
          data-skill-chip
        >
          skill {s.scope}/{s.name}
        </div>
      ))}
      {packSkills.length > 0 && (
        <div
          className="chip mono"
          data-pack-skills-chip
          title={packSkills.map((s) => `${s.command} — ${s.name}`).join(", ")}
        >
          pack skills · {packSkills.length}
        </div>
      )}
      {surface.mcp_servers.map((s) => (
        <div className="chip" key={s.id} data-mcp-chip>
          mcp {s.name}
        </div>
      ))}
    </>
  );
}

// Skills and MCP servers this session will load on the next turn. The
// settings forms still edit them; the ⓘ popover in the thread header is what
// the operator peeks at — quiet by default, details one click away.
function ThreadInfoPop({
  surface,
  error,
}: {
  surface: SessionSurface | null;
  error: string | null;
}) {
  const [open, setOpen] = useState(false);
  const wrapRef = useRef<HTMLSpanElement | null>(null);
  useEffect(() => {
    if (!open) return;
    const onKey = (ev: KeyboardEvent): void => {
      if (ev.key === "Escape") setOpen(false);
    };
    const onClick = (ev: MouseEvent): void => {
      if (
        wrapRef.current !== null &&
        !wrapRef.current.contains(ev.target as Node)
      ) {
        setOpen(false);
      }
    };
    document.addEventListener("keydown", onKey);
    document.addEventListener("mousedown", onClick);
    return () => {
      document.removeEventListener("keydown", onKey);
      document.removeEventListener("mousedown", onClick);
    };
  }, [open]);
  if (error !== null || surface === null) {
    return null;
  }
  const builtinTools = surface.builtin_mcp_tools ?? [];
  const packSkills = surface.pack_skills ?? [];
  if (
    surface.skills.length === 0 &&
    surface.mcp_servers.length === 0 &&
    builtinTools.length === 0 &&
    packSkills.length === 0
  ) {
    return null;
  }
  return (
    <span className="head-info-wrap" ref={wrapRef}>
      <button
        type="button"
        className="btn btn-quiet head-info-btn"
        data-thread-info-toggle
        aria-haspopup="dialog"
        aria-expanded={open}
        title="This thread's session surface"
        onClick={() => setOpen((o) => !o)}
      >
        ⓘ
      </button>
      {open && (
        <div className="head-info-pop" role="dialog" data-session-surface>
          <SessionSurfaceChips surface={surface} />
        </div>
      )}
    </span>
  );
}

// --- the durable transcript (Task 9.5) ---------------------------------------

const ConversationView = memo(function ConversationView({
  threadId,
  msgs,
  artifacts,
  harnesses,
  liveSteerLines,
  currentWorktreeHead,
  reviewDrawerOpen = false,
  onReviewChanges,
  onDeleteArtifact,
}: {
  threadId: string | null;
  msgs: MessagesResponse | null;
  artifacts: VisualArtifact[];
  harnesses: HarnessInfo[] | null;
  // Steer dedupe: the thread's live steer lines; only forwarded to the
  // RUNNING turn's TurnBlock (finished turns render their steer rows durably).
  liveSteerLines?: readonly string[];
  currentWorktreeHead?: string | null;
  reviewDrawerOpen?: boolean;
  onReviewChanges?: (filePath?: string) => void;
  onDeleteArtifact: (artifactId: string) => void;
}) {
  const { byTurn, artifactsByTurn, orphanArtifacts } = useMemo(() => {
    const bt = new Map<string, MessageView[]>();
    if (msgs !== null) {
      for (const m of msgs.messages) {
        const list = bt.get(m.turn_id) ?? [];
        list.push(m);
        bt.set(m.turn_id, list);
      }
    }
    const turnIds = new Set((msgs?.turns ?? []).map((t) => t.id));
    const abt = new Map<string, VisualArtifact[]>();
    const orphans: VisualArtifact[] = [];
    for (const a of artifacts) {
      if (a.turn_id && turnIds.has(a.turn_id)) {
        const list = abt.get(a.turn_id) ?? [];
        list.push(a);
        abt.set(a.turn_id, list);
      } else {
        orphans.push(a);
      }
    }
    return { byTurn: bt, artifactsByTurn: abt, orphanArtifacts: orphans };
  }, [msgs, artifacts]);

  if (msgs === null) {
    return (
      <div className="meta" data-conversation-loading>
        loading transcript…
      </div>
    );
  }
  if (msgs.turns.length === 0 && orphanArtifacts.length === 0) {
    return null;
  }
  return (
    <div className="conversation" data-conversation>
      {msgs.turns.map((turn, idx) => (
        <TurnBlock
          key={turn.id}
          threadId={threadId}
          turn={turn}
          messages={byTurn.get(turn.id) ?? EMPTY_MESSAGES}
          artifacts={artifactsByTurn.get(turn.id) ?? EMPTY_ARTIFACTS}
          harnesses={harnesses}
          isLatestTurn={idx === msgs.turns.length - 1}
          liveSteerLines={
            turn.state === "running" ? liveSteerLines : EMPTY_STEER_LINES
          }
          currentWorktreeHead={currentWorktreeHead}
          reviewDrawerOpen={reviewDrawerOpen}
          onReviewChanges={onReviewChanges}
          onDeleteArtifact={onDeleteArtifact}
        />
      ))}
      {orphanArtifacts.length > 0 && (
        <VisualArtifactList
          artifacts={orphanArtifacts}
          onDelete={onDeleteArtifact}
        />
      )}
    </div>
  );
});
