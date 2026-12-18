// PR inline actions (Stage F): two-click confirm state machine + the REST
// path for the action endpoint. Pure — unit-tested in plain Node.
//
// The endpoint lives next to the existing watch/unwatch routes in api.ts:
//   /api/v1/threads/{threadId}/pulls/{prId}/action
// (api.ts itself is owned by Stage E and is NOT edited here; the path builder
// mirrors its prefix exactly so the two cannot drift.)

export type PrActionKind = "approve" | "request_changes" | "merge" | "close";

export const PR_ACTIONS: readonly PrActionKind[] = [
  "approve",
  "request_changes",
  "merge",
  "close",
] as const;

/** The action endpoint path, matching api.ts's pulls route prefix. */
export function prActionPath(threadId: string, prId: string): string {
  return `/api/v1/threads/${encodeURIComponent(threadId)}/pulls/${encodeURIComponent(prId)}/action`;
}

/** Actions that need a two-click confirm before they execute. */
export function isDestructiveAction(kind: PrActionKind): boolean {
  return kind === "request_changes" || kind === "merge" || kind === "close";
}

/** The confirm label the armed button shows (Reject carries a note prompt). */
export function prActionConfirmLabel(kind: PrActionKind): string {
  switch (kind) {
    case "merge":
      return "Confirm merge?";
    case "close":
      return "Confirm close?";
    case "request_changes":
      return "Confirm request changes?";
    case "approve":
      return "Approve";
  }
}

export interface PrActionUiState {
  /** The action currently armed for a second click, if any. */
  armed: PrActionKind | null;
  /** The action currently submitting (busy state). */
  busy: PrActionKind | null;
  /** Optional short note for a rejecting review. */
  note: string;
}

export const IDLE_PR_ACTION_STATE: PrActionUiState = Object.freeze({
  armed: null,
  busy: null,
  note: "",
});

/**
 * First click on an action: destructive actions arm (a second click
 * executes); non-destructive actions execute immediately. Any click while
 * an action is armed either executes it (same action) or re-arms/disarms.
 * Esc / Cancel always disarms.
 */
export function armOrExecute(
  state: PrActionUiState,
  kind: PrActionKind,
): { state: PrActionUiState; execute: boolean } {
  if (state.busy !== null) return { state, execute: false };
  if (!isDestructiveAction(kind)) {
    return { state: { ...state, busy: kind, armed: null }, execute: true };
  }
  if (state.armed === kind) {
    return { state: { ...state, busy: kind, armed: null }, execute: true };
  }
  return { state: { ...state, armed: kind, busy: null }, execute: false };
}

/** Esc/Cancel: disarm, keep a busy submission running. */
export function disarmPrAction(state: PrActionUiState): PrActionUiState {
  return { armed: null, busy: state.busy, note: "" };
}

/** A submission finished (success or failure): clear the busy slot. */
export function settlePrAction(state: PrActionUiState): PrActionUiState {
  return { armed: null, busy: null, note: state.note };
}

/**
 * Whether the chip carries inline action buttons: only a pull that is
 * still open and unmerged can be approved/rejected/merged/closed. Pure so
 * ThreadPullsBar and its tests share one definition.
 */
export function isActionablePull(
  pr: Pick<{ pr_state: string; merged: boolean }, "pr_state" | "merged">,
): boolean {
  return pr.pr_state === "open" && !pr.merged;
}