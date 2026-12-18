import type {
  DoneEvidence,
  PayloadDone,
  PayloadSessionStopped,
  ToolEvidence,
} from "./events";
import type { DecisionRecord, PlanEntry, TurnReceipt } from "./api";

// The rail dock is a LEFT/RIGHT choice only (horizontal top/bottom docks were
// retired: they fought the view layout and were barely usable).
export type RailDock = "left" | "right";

/** localStorage key for the persisted dock choice. */
export const RAIL_DOCK_KEY = "wb.railDock";

/** The supported dock choices, in toggle-UI order. */
export const RAIL_DOCKS: RailDock[] = ["left", "right"];

/**
 * Load the persisted dock. Only left/right are supported; a persisted "right"
 * is honored for users who explicitly swapped it. Anything else (unset,
 * garbage, or retired "top"/"bottom" values) migrates cleanly to the "left"
 * default.
 */
export function loadRailDock(storage: {
  getItem(key: string): string | null;
}): RailDock {
  try {
    const v = storage.getItem(RAIL_DOCK_KEY);
    if (v === "right") return "right";
  } catch {
    // storage unavailable (private mode) — the default stands
  }
  return "left";
}

export type HostExecElevatedStatus =
  | "awaiting_confirmation"
  | "completed"
  | "rejected"
  | "expired"
  | "cancelled"
  | "refused"
  | "failed"
  | "unavailable";

export interface HostExecElevatedState {
  status: HostExecElevatedStatus;
  confirm_url?: string;
  short?: string;
  expires_at?: string;
  run_as?: string;
  opsd_request_id?: string;
  audit_seq?: number;
  exit_code?: number;
  timed_out?: boolean;
  reason?: string;
  error?: string;
}

export interface ToolLine {
  call_id: string;
  tool: string;
  args_excerpt: string;
  // A policy_denied attempt (denied tier) renders as a tool line in the
  // error state carrying the reason (contract §4: a denied attempt is
  // visible, never silent).
  denied?: string;
  // Evidence linkage (contract §4): present iff this call was the approved
  // outcome of a held decision — the line and its approval record reference
  // each other.
  decision_id?: string;
  // The harness did this without asking or routing it (D40 §6.2).
  unrouted?: boolean;
  // D57: elevated host_exec confirmation/execution lifecycle state.
  elevated?: HostExecElevatedState;
  // Auto-review metadata (Wave 2B): rendered as a calm chip in the head row.
  auto_review?: Record<string, unknown>;
  end?: {
    ok: boolean;
    duration_ms: number;
    result_excerpt?: string;
    evidence: ToolEvidence;
    unrouted?: boolean;
    // Auto-review metadata from the tool_end frame (Wave 2B).
    auto_review?: Record<string, unknown>;
  };
}

// The approval-queue entry is the decision record itself (policy contract
// §3), sourced from the thread's /held endpoint — the frames are triggers,
// the record is the content (args, status, outcome). Pending stays warm;
// a recorded decision is never restyled as pending.
export interface Transcript {
  model: string | null;
  text: string;
  // The harness's reasoning for this turn, streamed as thought_delta and
  // kept out of the reply text.
  thought: string;
  plan: PlanEntry[];
  tools: ToolLine[];
  held: DecisionRecord[];
  done: (PayloadDone & { evidence: DoneEvidence }) | null;
  receipt: TurnReceipt | null;
  stopped: PayloadSessionStopped | null;
}

export const emptyTranscript = (model: string | null): Transcript => ({
  model,
  text: "",
  thought: "",
  plan: [],
  tools: [],
  held: [],
  done: null,
  receipt: null,
  stopped: null,
});

export interface LiveState {
  session: { id: string; status: string; model: string; started_at?: string } | null;
  held: boolean;
  // True once /held (or a live held_step frame) has hydrated held state for this thread;
  // until then, sidebar subagent visibility falls back to REST pending_decision_count.
  heldHydrated?: boolean;
  reconnected: boolean;
  transcript: Transcript;
  hasRun: boolean;
}

export const emptyLive = (): LiveState => ({
  session: null,
  held: false,
  heldHydrated: false,
  reconnected: false,
  transcript: emptyTranscript(null),
  hasRun: false,
});

export const RIGHT_RAIL_OPEN_KEY = "wb.rightRailOpen";

export interface StorageLike {
  getItem(key: string): string | null;
  setItem?(key: string, value: string): void;
}

export function loadRightRailOpen(storage?: StorageLike | null): boolean {
  if (!storage) return false;
  try {
    return storage.getItem(RIGHT_RAIL_OPEN_KEY) === "true";
  } catch {
    return false;
  }
}

export function saveRightRailOpen(
  storage: StorageLike | null | undefined,
  open: boolean,
): void {
  if (!storage || typeof storage.setItem !== "function") return;
  try {
    storage.setItem(RIGHT_RAIL_OPEN_KEY, open ? "true" : "false");
  } catch {
    // Ignore restricted/quota storage failures.
  }
}

/**
 * Pure guard for the `]` global hotkey: ignores modified combos or events
 * originating inside editable inputs/textareas/selects.
 */
export function shouldHandleDrawerHotkey(ev: {
  key: string;
  metaKey?: boolean;
  ctrlKey?: boolean;
  altKey?: boolean;
  target?:
    | EventTarget
    | {
        tagName?: string;
        isContentEditable?: boolean;
        closest?: (selector: string) => unknown;
      }
    | null;
}): boolean {
  if (ev.key !== "]") return false;
  if (ev.metaKey || ev.ctrlKey || ev.altKey) return false;
  const t = ev.target as {
    tagName?: string;
    isContentEditable?: boolean;
    closest?: (selector: string) => unknown;
  } | null;
  if (t) {
    const tag = (t.tagName ?? "").toUpperCase();
    if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") {
      return false;
    }
    if (t.isContentEditable) return false;
    if (typeof t.closest === "function" && t.closest("[contenteditable='true']")) {
      return false;
    }
  }
  return true;
}
