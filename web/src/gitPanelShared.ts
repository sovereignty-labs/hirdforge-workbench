import type { Diff, Thread } from "./api";

// A thread with no turns yet: say where the agent will work and under what
// rules, so the first prompt is an informed one.
export function workspaceOwnershipInfo(thread: Thread): {
  label: string;
  shortLabel: string;
  tone: "good" | "warn" | "neutral";
} {
  switch (thread.workspace_ownership) {
    case "root":
      return { label: "project root", shortLabel: "Project root", tone: "warn" };
    case "external":
      return { label: "existing worktree", shortLabel: "Worktree", tone: "neutral" };
    default:
      return { label: "isolated worktree", shortLabel: "Isolated", tone: "good" };
  }
}

export const WORKTREE_DRAWER_WIDTH_KEY = "workbench.worktreeDrawerWidth";
export const DEFAULT_WORKTREE_DRAWER_WIDTH = 540;
export const MIN_WORKTREE_DRAWER_WIDTH = 380;
export const MAX_WORKTREE_DRAWER_WIDTH = 1120;
export const SPLIT_COMFORT_WIDTH_THRESHOLD = 820;
export const SPLIT_COMFORT_VIEWPORT_THRESHOLD = 1440;

export interface DrawerExpandState {
  expanded: boolean;
  autoExpandedBySplit: boolean;
}

export const INITIAL_DRAWER_EXPAND_STATE: DrawerExpandState = {
  expanded: false,
  autoExpandedBySplit: false,
};

/**
 * Width-aware Split expansion state machine for the Worktree Review Drawer:
 * - Switching to Split auto-expands the drawer when the current drawer width
 *   is below `SPLIT_COMFORT_WIDTH_THRESHOLD` (or the viewport is narrower than
 *   `SPLIT_COMFORT_VIEWPORT_THRESHOLD`), so both side-by-side columns have
 *   enough horizontal room without clipping.
 * - Switching back to Unified restores the previous non-expanded width ONLY
 *   when the drawer was auto-expanded by Split — never clobbering an explicit
 *   manual expand toggle.
 */
export function transitionDrawerForViewMode(
  state: DrawerExpandState,
  nextMode: "unified" | "split",
  drawerWidth: number,
  viewportWidth?: number,
): DrawerExpandState {
  if (nextMode === "split") {
    if (state.expanded) return state;
    const narrowDrawer = drawerWidth < SPLIT_COMFORT_WIDTH_THRESHOLD;
    const narrowViewport =
      typeof viewportWidth === "number" &&
      viewportWidth > 0 &&
      viewportWidth < SPLIT_COMFORT_VIEWPORT_THRESHOLD;
    if (narrowDrawer || narrowViewport) {
      return { expanded: true, autoExpandedBySplit: true };
    }
    return state;
  }
  if (state.autoExpandedBySplit) {
    return { expanded: false, autoExpandedBySplit: false };
  }
  return state;
}

/**
 * Explicit user toggle on the drawer's expand button: clears Split auto-expand
 * ownership so subsequent Unified/Split switches never override manual choice.
 */
export function toggleManualDrawerExpand(
  state: DrawerExpandState,
): DrawerExpandState {
  return { expanded: !state.expanded, autoExpandedBySplit: false };
}

export function clampWorktreeDrawerWidth(width: number, viewportWidth?: number): number {
  const maxByViewport =
    typeof viewportWidth === "number" && viewportWidth > 0
      ? Math.max(MIN_WORKTREE_DRAWER_WIDTH, Math.floor(viewportWidth * 0.85))
      : MAX_WORKTREE_DRAWER_WIDTH;
  const maxAllowed = Math.min(MAX_WORKTREE_DRAWER_WIDTH, maxByViewport);
  if (!Number.isFinite(width)) return DEFAULT_WORKTREE_DRAWER_WIDTH;
  return Math.max(MIN_WORKTREE_DRAWER_WIDTH, Math.min(maxAllowed, Math.round(width)));
}

export function loadWorktreeDrawerWidth(
  storage?: Pick<Storage, "getItem"> | null,
): number {
  try {
    const store = storage ?? (typeof localStorage !== "undefined" ? localStorage : null);
    const raw = store?.getItem(WORKTREE_DRAWER_WIDTH_KEY);
    if (!raw) return DEFAULT_WORKTREE_DRAWER_WIDTH;
    const parsed = Number.parseInt(raw, 10);
    if (!Number.isFinite(parsed)) return DEFAULT_WORKTREE_DRAWER_WIDTH;
    return clampWorktreeDrawerWidth(parsed);
  } catch {
    return DEFAULT_WORKTREE_DRAWER_WIDTH;
  }
}

export function saveWorktreeDrawerWidth(
  width: number,
  storage?: Pick<Storage, "setItem"> | null,
): void {
  try {
    const store = storage ?? (typeof localStorage !== "undefined" ? localStorage : null);
    store?.setItem(WORKTREE_DRAWER_WIDTH_KEY, String(clampWorktreeDrawerWidth(width)));
  } catch {
    // Storage unavailable (private mode / quota); fail quietly.
  }
}

/**
 * Formats a factual ahead/behind indicator that never implies conflict-free merge.
 */
export function formatAheadBehindLabel(
  ahead: number,
  behind: number,
  baseRef: string,
): string {
  const base = baseRef.trim() || "base";
  return `${ahead} ahead · ${behind} behind ${base}`;
}

/**
 * Formats a consistent, non-conflicting worktree identity for the drawer header.
 * Machine-generated internal branches (`wb/...`) display as "Isolated worktree"
 * (with full branch in tooltip) while custom branches display as "Isolated · <branch>".
 */
export function formatWorktreeIdentity(
  thread: Thread,
  liveBranch?: string,
): { primary: string; branch: string | null; fullBranch: string } {
  const wsMeta = workspaceOwnershipInfo(thread);
  const rawBranch = (liveBranch || thread.branch || "").trim();
  const ownership = thread.workspace_ownership ?? "owned";

  if (ownership === "root") {
    return {
      primary: wsMeta.shortLabel,
      branch: rawBranch || thread.base_branch || null,
      fullBranch: rawBranch || thread.base_branch || "",
    };
  }

  if (rawBranch === "" || rawBranch.startsWith("wb/")) {
    return {
      primary: ownership === "external" ? "Existing worktree" : "Isolated worktree",
      branch: null,
      fullBranch: rawBranch,
    };
  }

  return {
    primary: wsMeta.shortLabel,
    branch: rawBranch,
    fullBranch: rawBranch,
  };
}

export interface ComposerInsertRequest {
  threadId: string;
  nonce: number;
  text: string;
}

/**
 * Inserts a file/hunk reference (e.g. `@src/math.js:10-24 `) into an existing
 * composer draft while preserving all prior text and ensuring clean spacing.
 */
export function insertReferenceIntoDraft(
  existingDraft: string,
  reference: string,
): string {
  const ref = reference.trim();
  if (ref === "") return existingDraft;
  if (existingDraft === "") return `${ref} `;
  const needsSpace = !/\s$/.test(existingDraft);
  return `${existingDraft}${needsSpace ? " " : ""}${ref} `;
}

/**
 * Selects the pending composer insertion matching `threadId`, returning null
 * for every other thread (prevents cross-thread contamination in single-stream
 * and tiled Composer views).
 */
export function selectComposerInsertForThread(
  pending: ComposerInsertRequest | null,
  threadId: string,
): ComposerInsertRequest | null {
  if (!pending || pending.threadId !== threadId) return null;
  return pending;
}

/**
 * Stateful consumption helper shared by Composer and behavioral tests.
 * Applies `request` at most once and only when `request.threadId === threadId`.
 */
export function applyComposerInsertForThread(opts: {
  threadId: string;
  currentDraft: string;
  request: ComposerInsertRequest | null | undefined;
  lastAppliedNonce: number;
  onConsume?: (nonce: number) => void;
}): { applied: boolean; nextDraft: string; lastAppliedNonce: number } {
  const { threadId, currentDraft, request, lastAppliedNonce, onConsume } = opts;
  if (
    !request ||
    request.threadId !== threadId ||
    request.nonce === lastAppliedNonce
  ) {
    return { applied: false, nextDraft: currentDraft, lastAppliedNonce };
  }
  const nextDraft = insertReferenceIntoDraft(currentDraft, request.text);
  onConsume?.(request.nonce);
  return { applied: true, nextDraft, lastAppliedNonce: request.nonce };
}

// --- Wave 3.7 PR 3 review fixes (B5 & B6) -----------------------------------

export interface TaggedWorktreeHead {
  head: string;
  epoch: string;
  order?: number;
}

export interface CachedDiffEntry {
  diff: Diff;
  threadId: string;
  fetchOrder: number;
}

/**
 * B5: Bounded LRU cache for thread diff scopes that tags each network fetch
 * with a monotonic `fetchOrder` and invalidates sibling cached scopes for the
 * same thread whenever a fresh network diff returns a different `worktree_head`.
 */
export class DiffScopeCache {
  private readonly entries = new Map<string, CachedDiffEntry>();
  private seq = 0;

  constructor(private readonly maxSize = 24) {}

  get(key: string): CachedDiffEntry | undefined {
    return this.entries.get(key);
  }

  has(key: string): boolean {
    return this.entries.has(key);
  }

  put(key: string, threadId: string, diff: Diff): CachedDiffEntry {
    const fetchOrder = ++this.seq;
    const freshHead = diff.worktree_head ?? "";
    if (freshHead !== "") {
      for (const [k, existing] of this.entries) {
        if (
          k !== key &&
          existing.threadId === threadId &&
          (existing.diff.worktree_head ?? "") !== freshHead
        ) {
          this.entries.delete(k);
        }
      }
    }
    if (this.entries.has(key)) this.entries.delete(key);
    const entry: CachedDiffEntry = { diff, threadId, fetchOrder };
    this.entries.set(key, entry);
    while (this.entries.size > this.maxSize) {
      const oldest = this.entries.keys().next().value;
      if (oldest === undefined) break;
      this.entries.delete(oldest);
    }
    return entry;
  }

  evictSiblings(threadId: string, exceptKey: string): void {
    for (const [k, existing] of this.entries) {
      if (k !== exceptKey && existing.threadId === threadId) {
        this.entries.delete(k);
      }
    }
  }

  clear(): void {
    this.entries.clear();
    this.seq = 0;
  }
}

/**
 * B5: Accepts a panel-derived worktree head update only when it is strictly
 * newer (higher fetch order) than any head already recorded for the same epoch,
 * so switching back to an older cached scope never overwrites a newer revision.
 */
export function acceptPanelWorktreeHead(
  current: TaggedWorktreeHead | null,
  next: { head: string; epoch: string; order: number },
): TaggedWorktreeHead | null {
  if (!next.head) return current;
  if (
    current &&
    current.epoch === next.epoch &&
    typeof current.order === "number" &&
    next.order <= current.order
  ) {
    return current;
  }
  return { head: next.head, epoch: next.epoch, order: next.order };
}

/**
 * B5: Reconciles the current worktree head for TurnReceipt freshness without
 * letting a stale panel-derived head override a newer messages snapshot after
 * a subsequent turn completes.
 */
export function reconcileWorktreeHead(opts: {
  msgsHead?: string | null;
  panelHead?: TaggedWorktreeHead | null;
  currentEpoch: string;
}): string | null {
  const { msgsHead, panelHead, currentEpoch } = opts;
  if (panelHead && panelHead.epoch === currentEpoch && panelHead.head !== "") {
    return panelHead.head;
  }
  return msgsHead && msgsHead !== "" ? msgsHead : null;
}

/**
 * B6: Explicit receipt-to-drawer navigation request.
 * - `file` set: expand/focus that exact file (switching scope to "all" if needed,
 *   or surfacing an inline missing-file notice when absent from the diff).
 * - `file` undefined: clear any prior focused-file highlight.
 */
export interface DiffNavigationRequest {
  file?: string;
  nonce: number;
}

export type DiffMissingReason = "removed" | "truncated" | "base_unavailable";

export type DiffMissingNoticeReason =
  | DiffMissingReason
  | "committed"
  | "uncommitted";

export type DiffNavResolution =
  | { kind: "idle" }
  | { kind: "clear" }
  | { kind: "focus"; file: string; index: number }
  | { kind: "switch_scope_all"; file: string }
  | { kind: "missing"; file: string; reason: DiffMissingReason };

export function formatDiffMissingNotice(reason: DiffMissingNoticeReason): string {
  switch (reason) {
    case "committed":
      return "has no uncommitted changes (committed on this worktree).";
    case "uncommitted":
      return "has no uncommitted changes.";
    case "truncated":
      return "may be omitted because this diff exceeded the display cap.";
    case "base_unavailable":
      return "may be in committed changes; base branch comparison is unavailable.";
    default:
      return "is no longer in this worktree diff.";
  }
}

/**
 * Resolves the accurate missing-file notice reason when viewing `Uncommitted`
 * changes. Only returns `"committed"` when `targetFile` is verified present in
 * the loaded/cached `All changes` file list for the same `worktree_head`.
 */
export function resolveUncommittedMissingReason(opts: {
  targetFile: string;
  baseReason: DiffMissingReason;
  currentWorktreeHead?: string | null;
  allDiff?: {
    worktree_head?: string;
    truncated?: boolean;
    base_unavailable?: boolean;
  } | null;
  allFiles?: readonly { path: string }[];
}): DiffMissingNoticeReason {
  const {
    targetFile,
    baseReason,
    currentWorktreeHead,
    allDiff,
    allFiles,
  } = opts;
  if (baseReason !== "removed") {
    return baseReason;
  }
  if (!allDiff || !allFiles) {
    return "uncommitted";
  }
  const allHead = allDiff.worktree_head ?? "";
  const uncommHead = currentWorktreeHead ?? "";
  if (!allHead || !uncommHead || allHead !== uncommHead) {
    return "uncommitted";
  }
  if (allFiles.some((f) => f.path === targetFile)) {
    return "committed";
  }
  if (allDiff.truncated) {
    return "truncated";
  }
  if (allDiff.base_unavailable) {
    return "base_unavailable";
  }
  return "removed";
}

export function resolveDiffNavigation(opts: {
  navRequest: DiffNavigationRequest | null | undefined;
  files: readonly { path: string }[];
  scope: "all" | "uncommitted";
  loadedScope?: "all" | "uncommitted" | null;
  loading: boolean;
  hasDiff: boolean;
  hasError?: boolean;
  alreadyEscalatedNonce: number;
  truncated?: boolean;
  baseUnavailable?: boolean;
}): DiffNavResolution {
  const {
    navRequest,
    files,
    scope,
    loadedScope,
    loading,
    hasDiff,
    hasError = false,
    alreadyEscalatedNonce,
    truncated = false,
    baseUnavailable = false,
  } = opts;
  if (!navRequest) return { kind: "idle" };
  const target = navRequest.file?.trim();
  if (!target) return { kind: "clear" };
  if (
    loading ||
    hasError ||
    !hasDiff ||
    (loadedScope !== undefined && loadedScope !== scope)
  ) {
    return { kind: "idle" };
  }
  const idx = files.findIndex((f) => f.path === target);
  if (idx >= 0) {
    return { kind: "focus", file: target, index: idx };
  }
  if (scope === "uncommitted" && alreadyEscalatedNonce !== navRequest.nonce) {
    return { kind: "switch_scope_all", file: target };
  }
  const reason: DiffMissingReason = truncated
    ? "truncated"
    : baseUnavailable
      ? "base_unavailable"
      : "removed";
  return { kind: "missing", file: target, reason };
}
