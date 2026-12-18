import {
  memo,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { createPortal } from "react-dom";
import {
  api,
  isAbortError,
  type Diff,
  type DiffContextResponse,
  type DiffScope,
  type GitPanelResult,
  type Thread,
} from "./api";
import { DiffViewer } from "./DiffViewer";
import {
  DiffScopeCache,
  formatAheadBehindLabel,
  formatDiffMissingNotice,
  formatWorktreeIdentity,
  resolveDiffNavigation,
  resolveUncommittedMissingReason,
  workspaceOwnershipInfo,
  type DiffMissingNoticeReason,
  type DiffNavigationRequest,
} from "./gitPanelShared";
import {
  parseLegacyDiffPayload,
  parseStructuredDiffFiles,
  type DiffFile,
} from "./unifiedDiff";

// Bounded module-level cache so closing and reopening the Worktree Review Drawer
// on the same thread + scope renders instantaneously instead of re-fetching.
// Tracks monotonic fetch order and invalidates sibling scopes when a fresh diff
// returns a newer worktree_head (B5).
const DIFF_CACHE_MAX = 24;
const diffCache = new DiffScopeCache(DIFF_CACHE_MAX);

export function clearDiffCacheForTest(): void {
  diffCache.clear();
}

function extractDiffFiles(d: Diff): DiffFile[] {
  if (Array.isArray(d.files)) {
    return parseStructuredDiffFiles(d.files);
  }
  return parseLegacyDiffPayload({
    staged: d.staged ?? "",
    unstaged: d.unstaged ?? "",
    untracked: d.untracked ?? "",
  });
}

function compactBranchName(branch: string | undefined, base: string | undefined): string {
  if (branch && branch.trim() !== "") return branch.trim();
  if (base && base.trim() !== "") return base.trim();
  return "no branch";
}

export interface WorktreePopoverRect {
  top: number;
  bottom: number;
  left: number;
  right: number;
}

export interface WorktreePopoverPosition {
  top: number;
  left: number;
  maxWidth: number;
  maxHeight: number;
}

const WT_POPOVER_MARGIN = 8;
const WT_POPOVER_GAP = 6;
const WT_POPOVER_MAX_WIDTH = 340;
const WT_POPOVER_DEFAULT_HEIGHT = 96;
const WT_POPOVER_MAX_HEIGHT = 240;

/**
 * Computes fixed viewport-clamped coordinates for the worktree path popover so
 * it never clips at 380px drawer width or near viewport edges (even inside
 * `overflow: hidden` drawer containers).
 */
export function computeWorktreePathPopoverPosition(
  anchorRect: WorktreePopoverRect,
  viewport: { width: number; height: number },
  popoverSize: { width?: number; height?: number } = {},
): WorktreePopoverPosition {
  const vw = Math.max(0, viewport.width);
  const vh = Math.max(0, viewport.height);
  const availW = Math.max(0, vw - WT_POPOVER_MARGIN * 2);
  const availH = Math.max(0, vh - WT_POPOVER_MARGIN * 2);
  const maxWidth = Math.min(WT_POPOVER_MAX_WIDTH, availW);
  const maxHeight = Math.min(WT_POPOVER_MAX_HEIGHT, availH);
  const popW = Math.min(popoverSize.width ?? maxWidth, maxWidth);
  const popH = Math.min(popoverSize.height ?? WT_POPOVER_DEFAULT_HEIGHT, maxHeight);

  // Align right edge with trigger by default, then clamp strictly inside viewport.
  const desiredLeft = anchorRect.right - popW;
  const maxLeft = Math.max(WT_POPOVER_MARGIN, vw - popW - WT_POPOVER_MARGIN);
  const left = Math.min(Math.max(WT_POPOVER_MARGIN, desiredLeft), maxLeft);

  // Place below the trigger if it fits, otherwise flip above, then clamp.
  let desiredTop = anchorRect.bottom + WT_POPOVER_GAP;
  if (
    desiredTop + popH > vh - WT_POPOVER_MARGIN &&
    anchorRect.top - popH - WT_POPOVER_GAP >= WT_POPOVER_MARGIN
  ) {
    desiredTop = anchorRect.top - popH - WT_POPOVER_GAP;
  }
  const maxTop = Math.max(WT_POPOVER_MARGIN, vh - popH - WT_POPOVER_MARGIN);
  const top = Math.min(Math.max(WT_POPOVER_MARGIN, desiredTop), maxTop);

  return {
    top: Math.round(top),
    left: Math.round(left),
    maxWidth: Math.round(maxWidth),
    maxHeight: Math.round(maxHeight),
  };
}

export function WorktreePathPopover({
  worktreePath,
  copied,
  onCopy,
  position,
  popoverRef,
  portalContainer,
}: {
  worktreePath: string;
  copied: boolean;
  onCopy: () => void;
  position?: WorktreePopoverPosition | null;
  popoverRef?: React.Ref<HTMLDivElement>;
  portalContainer?: Element | null;
}) {
  const style =
    position !== undefined && position !== null
      ? {
          position: "fixed" as const,
          top: `${position.top}px`,
          left: `${position.left}px`,
          maxWidth: `${position.maxWidth}px`,
          maxHeight: `${position.maxHeight}px`,
          overflowY: "auto" as const,
        }
      : undefined;

  const content = (
    <div
      ref={popoverRef}
      className="wt-path-popover"
      role="dialog"
      aria-label="Worktree path"
      data-git-worktree-popover
      style={style}
      onClick={(ev) => ev.stopPropagation()}
    >
      <div className="wt-path-popover-head">
        <span className="wt-path-popover-label">Worktree path</span>
        <button
          type="button"
          className="dv-icon-btn"
          data-copy-worktree-path
          title={copied ? "Copied worktree path" : "Copy worktree path"}
          aria-label="Copy worktree path"
          onClick={onCopy}
        >
          {copied ? "✓" : "⎘"}
        </button>
      </div>
      <div className="wt-path-popover-text mono" title={worktreePath}>
        {worktreePath}
      </div>
    </div>
  );

  const target =
    portalContainer !== undefined
      ? portalContainer
      : typeof document !== "undefined"
        ? document.body
        : null;
  return target !== null ? createPortal(content, target) : content;
}

export interface GitPanelProps {
  thread: Thread;
  liveNonce: string;
  expanded?: boolean;
  onToggleExpand?: () => void;
  onViewModeChange?: (mode: "unified" | "split") => void;
  onClose?: () => void;
  onAskCode?: (reference: string) => void;
  onWorkspaceChanged?: () => void;
  onWorktreeHeadChange?: (head: string, fetchOrder?: number) => void;
  onError: (message: string) => void;
  /** Explicit receipt navigation request: set `file` to focus/expand or omit `file` to clear highlight. */
  navRequest?: DiffNavigationRequest | null;
  /** Injectable for tests; defaults to api.threadDiff / api.threadDiffContext. */
  fetchDiff?: (
    id: string,
    opts?: { signal?: AbortSignal; scope?: DiffScope },
  ) => Promise<Diff>;
  fetchContext?: (
    params: { file: string; start: number; end: number; section?: string },
    opts?: { signal?: AbortSignal },
  ) => Promise<DiffContextResponse>;
  /** Initial view/scope overrides (primarily for deterministic rendering/tests). */
  initialScope?: DiffScope;
  initialViewMode?: "unified" | "split";
  initialWrapLines?: boolean;
  initialDiff?: Diff | null;
}

export function GitPanel({
  thread,
  liveNonce,
  expanded = false,
  onToggleExpand,
  onViewModeChange,
  onClose,
  onAskCode,
  onWorkspaceChanged,
  onWorktreeHeadChange,
  onError,
  navRequest = null,
  fetchDiff,
  fetchContext,
  initialScope = "all",
  initialViewMode = "unified",
  initialWrapLines = false,
  initialDiff = null,
}: GitPanelProps) {
  const bridge = typeof window !== "undefined" ? window.workbenchDesktop : undefined;
  const hasWorktree = thread.worktree_path !== "";
  const wsMeta = workspaceOwnershipInfo(thread);
  const shared = thread.shared_workspace_threads ?? 0;
  const canHandoff =
    thread.workspace_ownership === "root" &&
    !thread.archived_at &&
    thread.session === null;

  const [scope, setScope] = useState<DiffScope>(initialScope);
  const [viewMode, setViewMode] = useState<"unified" | "split">(initialViewMode);
  const [wrapLines, setWrapLines] = useState<boolean>(initialWrapLines);
  const selectViewMode = useCallback(
    (nextMode: "unified" | "split") => {
      setViewMode(nextMode);
      onViewModeChange?.(nextMode);
    },
    [onViewModeChange],
  );
  const [pathInfoOpen, setPathInfoOpen] = useState(false);
  const [pathPopoverPos, setPathPopoverPos] = useState<WorktreePopoverPosition | null>(
    null,
  );
  const pathTriggerRef = useRef<HTMLButtonElement>(null);
  const pathPopoverRef = useRef<HTMLDivElement>(null);
  const [nonceTick, setNonceTick] = useState(0);
  const [busy, setBusy] = useState<string | null>(null);
  const [result, setResult] = useState<GitPanelResult | null>(null);
  const [failure, setFailure] = useState<string | null>(null);
  const [commitOpen, setCommitOpen] = useState(false);
  const [commitMsg, setCommitMsg] = useState("");
  const [publishOpen, setPublishOpen] = useState(false);
  const [handoffOpen, setHandoffOpen] = useState(false);
  const [handoffBranch, setHandoffBranch] = useState("");
  const [handoffBase, setHandoffBase] = useState("");
  const [handoffNote, setHandoffNote] = useState<string | null>(null);
  const [copiedPath, setCopiedPath] = useState(false);
  const [missingNavNotice, setMissingNavNotice] = useState<{
    file: string;
    reason: DiffMissingNoticeReason;
  } | null>(null);
  const escalatedNavNonceRef = useRef(0);
  const lastPublishedHeadOrderRef = useRef(0);
  const bodyScrollRef = useRef<HTMLDivElement>(null);

  const publishWorktreeHead = useCallback(
    (head: string | undefined, fetchOrder: number) => {
      if (!head || fetchOrder <= lastPublishedHeadOrderRef.current) return;
      lastPublishedHeadOrderRef.current = fetchOrder;
      onWorktreeHeadChange?.(head, fetchOrder);
    },
    [onWorktreeHeadChange],
  );

  const publishRef = useRef<HTMLDivElement>(null);
  const commitInputRef = useRef<HTMLInputElement>(null);

  const nonce = `${liveNonce}:${nonceTick}`;
  const cacheKey = `${thread.id}:${scope}:${nonce}`;

  const [diff, setDiff] = useState<Diff | null>(
    () => initialDiff ?? diffCache.get(cacheKey)?.diff ?? null,
  );
  const [loadedScope, setLoadedScope] = useState<DiffScope | null>(() =>
    initialDiff !== null || diffCache.has(cacheKey) ? initialScope : null,
  );
  const [diffGeneration, setDiffGeneration] = useState(0);
  const [diffError, setDiffError] = useState<string | null>(null);
  const [loadingDiff, setLoadingDiff] = useState<boolean>(
    hasWorktree && initialDiff === null && !diffCache.has(cacheKey),
  );

  // Reset transient per-thread state on thread switch.
  useEffect(() => {
    setResult(null);
    setFailure(null);
    setCommitOpen(false);
    setCommitMsg("");
    setPublishOpen(false);
    setPathInfoOpen(false);
    setHandoffOpen(false);
    setHandoffBranch("");
    setHandoffBase("");
    setHandoffNote(null);
    setMissingNavNotice(null);
    setLoadedScope(null);
    escalatedNavNonceRef.current = 0;
    lastPublishedHeadOrderRef.current = 0;
  }, [thread.id]);

  // Focus commit input when opened.
  useEffect(() => {
    if (commitOpen) {
      commitInputRef.current?.focus();
    }
  }, [commitOpen]);

  // Close Publish menu on outside click or Escape.
  useEffect(() => {
    if (!publishOpen) return;
    const onPointerDown = (ev: MouseEvent) => {
      if (publishRef.current && !publishRef.current.contains(ev.target as Node)) {
        setPublishOpen(false);
      }
    };
    const onKeyDown = (ev: KeyboardEvent) => {
      if (ev.key === "Escape") setPublishOpen(false);
    };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [publishOpen]);

  // Position and dismiss the portaled worktree path popover cleanly.
  const updatePathPopoverPosition = useCallback(() => {
    const trigger = pathTriggerRef.current;
    if (!trigger || typeof window === "undefined") return;
    const rect = trigger.getBoundingClientRect();
    const popRect = pathPopoverRef.current?.getBoundingClientRect();
    setPathPopoverPos(
      computeWorktreePathPopoverPosition(
        rect,
        { width: window.innerWidth, height: window.innerHeight },
        popRect ? { width: popRect.width, height: popRect.height } : {},
      ),
    );
  }, []);

  useLayoutEffect(() => {
    if (!pathInfoOpen) {
      setPathPopoverPos(null);
      return;
    }
    updatePathPopoverPosition();
  }, [pathInfoOpen, updatePathPopoverPosition]);

  useEffect(() => {
    if (!pathInfoOpen) return;
    const onPointerDown = (ev: MouseEvent) => {
      const target = ev.target as Node;
      if (
        pathTriggerRef.current?.contains(target) ||
        pathPopoverRef.current?.contains(target)
      ) {
        return;
      }
      setPathInfoOpen(false);
    };
    const onKeyDown = (ev: KeyboardEvent) => {
      if (ev.key === "Escape") setPathInfoOpen(false);
    };
    const onReposition = () => updatePathPopoverPosition();
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    window.addEventListener("resize", onReposition);
    window.addEventListener("scroll", onReposition, true);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("resize", onReposition);
      window.removeEventListener("scroll", onReposition, true);
    };
  }, [pathInfoOpen, updatePathPopoverPosition]);

  // AbortController + sequence counter guard: switching threads or scopes
  // while a diff fetch is in flight can never let a stale response win.
  const seqRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);

  const loadDiff = useCallback(
    async (opts?: { force?: boolean }): Promise<void> => {
      if (!hasWorktree) {
        setDiff(null);
        setLoadedScope(null);
        setDiffError(null);
        setLoadingDiff(false);
        return;
      }
      abortRef.current?.abort();
      const ac = new AbortController();
      abortRef.current = ac;
      const seq = ++seqRef.current;
      const key = `${thread.id}:${scope}:${nonce}`;

      if (opts?.force !== true) {
        const cached = diffCache.get(key);
        if (cached !== undefined) {
          setDiff(cached.diff);
          setLoadedScope(scope);
          publishWorktreeHead(cached.diff.worktree_head, cached.fetchOrder);
          setDiffGeneration((g) => g + 1);
          setDiffError(null);
          setLoadingDiff(false);
          return;
        }
      }

      setLoadingDiff(true);
      try {
        const loader = fetchDiff ?? api.threadDiff;
        const d = await loader(thread.id, { signal: ac.signal, scope });
        if (ac.signal.aborted || seq !== seqRef.current) return;
        const entry = diffCache.put(key, thread.id, d);
        if (opts?.force === true) {
          diffCache.evictSiblings(thread.id, key);
        }
        setDiff(d);
        setLoadedScope(scope);
        publishWorktreeHead(entry.diff.worktree_head, entry.fetchOrder);
        setDiffGeneration((g) => g + 1);
        setDiffError(null);
      } catch (e) {
        if (ac.signal.aborted || isAbortError(e) || seq !== seqRef.current) return;
        setDiffError(e instanceof Error ? e.message : String(e));
        setDiff(null);
        setLoadedScope(null);
      } finally {
        if (!ac.signal.aborted && seq === seqRef.current) {
          setLoadingDiff(false);
        }
      }
    },
    [hasWorktree, thread.id, scope, nonce, fetchDiff, publishWorktreeHead],
  );

  useEffect(() => {
    if (initialDiff !== null) return;
    void loadDiff();
    return () => {
      seqRef.current += 1;
      abortRef.current?.abort();
    };
  }, [loadDiff, initialDiff]);

  const parsedFiles: DiffFile[] = useMemo(() => {
    if (!diff) return [];
    return extractDiffFiles(diff);
  }, [diff]);

  // B6: Resolve explicit receipt file deep-link navigation:
  // - switches scope to "all" if the file isn't in "uncommitted";
  // - clears highlight/notice when navRequest.file is omitted ("Review changes →");
  // - surfaces a clear inline notice when the file is no longer in the diff.
  useEffect(() => {
    const res = resolveDiffNavigation({
      navRequest,
      files: parsedFiles,
      scope,
      loadedScope,
      loading: loadingDiff,
      hasDiff: diff !== null,
      hasError: diffError !== null,
      alreadyEscalatedNonce: escalatedNavNonceRef.current,
      truncated: Boolean(diff?.truncated),
      baseUnavailable: Boolean(diff?.base_unavailable),
    });
    if (res.kind === "clear" || res.kind === "focus") {
      setMissingNavNotice(null);
      return;
    }
    if (res.kind === "idle") {
      if (loadingDiff || diffError !== null || loadedScope !== scope) {
        setMissingNavNotice(null);
      }
      return;
    }
    if (res.kind === "switch_scope_all" && navRequest) {
      escalatedNavNonceRef.current = navRequest.nonce;
      setMissingNavNotice(null);
      setScope("all");
      return;
    }
    if (res.kind === "missing") {
      let reason: DiffMissingNoticeReason = res.reason;
      if (scope === "uncommitted" && res.reason === "removed") {
        const allCachedDiff =
          diffCache.get(`${thread.id}:all:${nonce}`)?.diff ?? null;
        const allFiles = allCachedDiff
          ? extractDiffFiles(allCachedDiff)
          : undefined;
        reason = resolveUncommittedMissingReason({
          targetFile: res.file,
          baseReason: res.reason,
          currentWorktreeHead: diff?.worktree_head,
          allDiff: allCachedDiff,
          allFiles,
        });
      }
      setMissingNavNotice({ file: res.file, reason });
    }
  }, [navRequest, parsedFiles, scope, loadedScope, loadingDiff, diff, diffError, thread.id, nonce]);

  const allCount = diff?.all_count ?? (scope === "all" ? parsedFiles.length : undefined);
  const uncommittedCount =
    diff?.uncommitted_count ?? (scope === "uncommitted" ? parsedFiles.length : undefined);
  const ahead = diff?.ahead ?? diff?.ahead_commits ?? 0;
  const behind = diff?.behind ?? 0;
  const baseRefDisplay = diff?.base_ref || diff?.base_branch || thread.base_branch || "main";
  const identity = formatWorktreeIdentity(thread, diff?.branch);
  const branchDisplay = identity.fullBranch || compactBranchName(diff?.branch || thread.branch, baseRefDisplay);

  const handoff = async (): Promise<void> => {
    const branch = handoffBranch.trim();
    if (branch === "") return;
    setBusy("handoff");
    setFailure(null);
    setHandoffNote(null);
    try {
      const updated = await api.handoffWorktree(thread.id, {
        branch,
        ...(handoffBase.trim() ? { base_ref: handoffBase.trim() } : {}),
      });
      setHandoffBranch("");
      setHandoffBase("");
      setHandoffOpen(false);
      setHandoffNote(
        `Moved to isolated worktree on ${updated.branch}. Uncommitted files in project root were left untouched.`,
      );
      setNonceTick((n) => n + 1);
      onWorkspaceChanged?.();
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      setFailure(msg);
      onError(msg);
    } finally {
      setBusy(null);
    }
  };

  const commit = async (): Promise<void> => {
    const message = commitMsg.trim();
    if (message === "") return;
    setBusy("commit");
    setFailure(null);
    try {
      const res = await api.commitWorktree(thread.id, message);
      setResult(res);
      setCommitMsg("");
      setCommitOpen(false);
      setNonceTick((n) => n + 1);
    } catch (e) {
      setResult(null);
      setFailure(e instanceof Error ? e.message : String(e));
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };

  const act = async (
    action: "update-from-base" | "merge-to-base" | "push-branch" | "open-pull-request",
  ): Promise<void> => {
    setPublishOpen(false);
    setBusy(action);
    setFailure(null);
    try {
      const res =
        action === "update-from-base"
          ? await api.updateFromBase(thread.id)
          : action === "merge-to-base"
            ? await api.mergeToBase(thread.id)
            : action === "push-branch"
              ? await api.pushBranch(thread.id)
              : await api.openPullRequest(thread.id);
      setResult(res);
      setNonceTick((n) => n + 1);
    } catch (e) {
      setResult(null);
      setFailure(e instanceof Error ? e.message : String(e));
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };

  const openFolder = async (): Promise<void> => {
    setPublishOpen(false);
    if (!bridge?.openPath) return;
    try {
      const err = await bridge.openPath(thread.worktree_path);
      if (err !== "") onError(`open folder: ${err}`);
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    }
  };

  const copyWorktreePath = (): void => {
    setPublishOpen(false);
    if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
      void navigator.clipboard.writeText(thread.worktree_path);
    }
    setCopiedPath(true);
    setTimeout(() => setCopiedPath(false), 1400);
  };

  return (
    <div className="wt-drawer" data-git-panel>
      {/* Row 1: Tight 1-row header */}
      <header className="wt-head" data-wt-header>
        <div className="wt-head-left">
          <span
            className={`wt-owner-badge ws-pill-${wsMeta.tone}`}
            data-git-workspace-ownership={thread.workspace_ownership ?? "owned"}
            title={
              thread.worktree_path
                ? `${wsMeta.label}${branchDisplay ? ` · ${branchDisplay}` : ""}\n${thread.worktree_path}`
                : `${wsMeta.label}${branchDisplay ? ` · ${branchDisplay}` : ""}`
            }
          >
            <span className="wt-branch-glyph" aria-hidden="true">
              ⑂
            </span>
            <span className="wt-owner-label">{identity.primary}</span>
            {identity.branch && (
              <>
                <span className="wt-sep" aria-hidden="true">
                  ·
                </span>
                <span className="wt-branch-name mono">{identity.branch}</span>
              </>
            )}
          </span>
          {shared > 1 && (
            <span
              className="ws-pill ws-pill-warn wt-shared-pill"
              data-git-workspace-shared
              title={`Shared by ${shared} live threads`}
            >
              shared ({shared})
            </span>
          )}
          {hasWorktree && diff !== null && (
            <span
              className="wt-ahead-badge mono"
              data-diff-ahead
              title={`Commits relative to ${baseRefDisplay} (does not check for merge conflicts)`}
            >
              {formatAheadBehindLabel(ahead, behind, baseRefDisplay)}
            </span>
          )}
        </div>

        <div className="wt-head-right">
          {hasWorktree && (
            <span className="wt-path-info">
              <span className="sr-only" data-git-worktree-path>
                {thread.worktree_path}
              </span>
              <button
                ref={pathTriggerRef}
                type="button"
                className={"wt-icon-btn wt-path-info-btn" + (pathInfoOpen ? " active" : "")}
                data-git-worktree-info-toggle
                aria-haspopup="dialog"
                aria-expanded={pathInfoOpen}
                title={`Worktree path: ${thread.worktree_path}`}
                aria-label="Worktree path info"
                onClick={() => setPathInfoOpen((o) => !o)}
              >
                ⓘ
              </button>
              {pathInfoOpen && (
                <WorktreePathPopover
                  worktreePath={thread.worktree_path}
                  copied={copiedPath}
                  onCopy={copyWorktreePath}
                  position={pathPopoverPos}
                  popoverRef={pathPopoverRef}
                />
              )}
            </span>
          )}
          {hasWorktree && (
            <button
              type="button"
              className="wt-icon-btn"
              data-diff-refresh
              title="Refresh worktree diff"
              aria-label="Refresh worktree diff"
              disabled={loadingDiff}
              onClick={() => void loadDiff({ force: true })}
            >
              ↻
            </button>
          )}
          {onToggleExpand && (
            <button
              type="button"
              className={"wt-icon-btn" + (expanded ? " active" : "")}
              data-git-expand-toggle
              aria-pressed={expanded}
              title={expanded ? "Restore side-by-side drawer width" : "Expand review drawer to full width"}
              aria-label={expanded ? "Restore drawer width" : "Expand review drawer"}
              onClick={onToggleExpand}
            >
              {expanded ? "⤡" : "⛶"}
            </button>
          )}
          {onClose && (
            <button
              type="button"
              className="wt-icon-btn"
              data-git-close
              title="Close worktree review drawer"
              aria-label="close git panel"
              onClick={onClose}
            >
              ×
            </button>
          )}
        </div>
      </header>

      {/* Row 2: Clean subbar — All changes / Uncommitted lens + Unified / Split view */}
      {hasWorktree && (
        <div className="wt-subbar" data-wt-subbar>
          <div className="wt-seg" role="tablist" aria-label="Diff scope">
            <button
              type="button"
              role="tab"
              aria-selected={scope === "all"}
              className={"wt-seg-btn" + (scope === "all" ? " active" : "")}
              data-diff-scope="all"
              onClick={() => {
                setMissingNavNotice(null);
                setScope("all");
              }}
            >
              <span>All changes</span>
              {allCount !== undefined && (
                <span className="wt-seg-count mono" data-diff-count-all>
                  {allCount}
                </span>
              )}
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={scope === "uncommitted"}
              className={"wt-seg-btn" + (scope === "uncommitted" ? " active" : "")}
              data-diff-scope="uncommitted"
              onClick={() => {
                if (navRequest) {
                  escalatedNavNonceRef.current = navRequest.nonce;
                }
                setMissingNavNotice(null);
                setScope("uncommitted");
              }}
            >
              <span>Uncommitted</span>
              {uncommittedCount !== undefined && (
                <span className="wt-seg-count mono" data-diff-count-uncommitted>
                  {uncommittedCount}
                </span>
              )}
            </button>
          </div>

          <div className="wt-subbar-right">
            <button
              type="button"
              className={"wt-wrap-btn" + (wrapLines ? " active" : "")}
              data-diff-wrap-toggle
              aria-pressed={wrapLines}
              title={
                wrapLines
                  ? "Disable soft line wrap (horizontal scroll)"
                  : "Soft-wrap long lines"
              }
              onClick={() => setWrapLines((w) => !w)}
            >
              {wrapLines ? "Wrap: On" : "Wrap"}
            </button>
            <div className="wt-seg" role="radiogroup" aria-label="Diff view mode">
              <button
                type="button"
                role="radio"
                aria-checked={viewMode === "unified"}
                className={"wt-seg-btn" + (viewMode === "unified" ? " active" : "")}
                data-diff-view="unified"
                onClick={() => selectViewMode("unified")}
              >
                Unified
              </button>
              <button
                type="button"
                role="radio"
                aria-checked={viewMode === "split"}
                className={"wt-seg-btn" + (viewMode === "split" ? " active" : "")}
                data-diff-view="split"
                onClick={() => selectViewMode("split")}
              >
                Split
              </button>
            </div>
          </div>
        </div>
      )}

      {/* Scrollable Review Surface */}
      <div ref={bodyScrollRef} className="wt-body" data-diff-card>
        {handoffNote && (
          <div className="ws-handoff-note" data-handoff-note>
            {handoffNote}
          </div>
        )}

        {canHandoff && (
          <div className="wt-handoff-strip" data-worktree-handoff>
            <div className="wt-handoff-bar">
              <span className="meta">
                Running in project root. Move to an isolated worktree?
              </span>
              <button
                type="button"
                className="btn-mini"
                onClick={() => setHandoffOpen((o) => !o)}
              >
                {handoffOpen ? "Hide" : "Move…"}
              </button>
            </div>
            {handoffOpen && (
              <div className="ws-handoff-box">
                <div className="ws-handoff-fields">
                  <input
                    className="input mono"
                    data-handoff-branch
                    placeholder="new branch (e.g. feat/my-change)"
                    value={handoffBranch}
                    onChange={(e) => setHandoffBranch(e.target.value)}
                  />
                  <input
                    className="input mono"
                    data-handoff-base
                    placeholder="base ref (optional, default HEAD)"
                    value={handoffBase}
                    onChange={(e) => setHandoffBase(e.target.value)}
                  />
                </div>
                <button
                  type="button"
                  className="btn btn-primary"
                  data-handoff-submit
                  disabled={busy !== null || handoffBranch.trim() === ""}
                  onClick={() => void handoff()}
                >
                  {busy === "handoff" ? "moving…" : "move to worktree"}
                </button>
              </div>
            )}
          </div>
        )}

        {result !== null && (
          <div className="wt-banner wt-banner-ok" data-git-result>
            <div className="wt-banner-head">
              <span className="pill pill-live">
                <span className="dot dot-ok" aria-hidden />
                {result.action}
              </span>
              <span className="chip chip-ev mono" data-git-head>
                {result.head}
              </span>
              <button
                type="button"
                className="wt-icon-btn wt-banner-dismiss"
                aria-label="dismiss git result"
                onClick={() => setResult(null)}
              >
                ×
              </button>
            </div>
            {result.url ? (
              <a
                className="mono wt-pr-link"
                href={result.url}
                target="_blank"
                rel="noreferrer"
                data-git-pr-url
              >
                {result.url}
              </a>
            ) : null}
            {result.output && (
              <pre className="held-step mono wt-banner-pre" data-git-output>
                {result.output}
              </pre>
            )}
          </div>
        )}

        {failure !== null && (
          <div className="wt-banner wt-banner-err" data-git-failure>
            <div className="wt-banner-head">
              <span className="meta denied-text">git refused — nothing was guessed:</span>
              <button
                type="button"
                className="wt-icon-btn wt-banner-dismiss"
                aria-label="dismiss git error"
                onClick={() => setFailure(null)}
              >
                ×
              </button>
            </div>
            <pre className="held-step mono wt-banner-pre">{failure}</pre>
          </div>
        )}

        {scope === "all" && diff?.base_unavailable && (
          <div className="dv-banner-warn" data-diff-base-warning>
            {diff.comparison_warning ||
              `Base branch ${baseRefDisplay} could not be compared — showing uncommitted changes only.`}
          </div>
        )}

        {missingNavNotice !== null && (
          <div className="dv-banner-warn" data-diff-file-missing={missingNavNotice.reason}>
            <span>
              <span className="mono">{missingNavNotice.file}</span>{" "}
              {formatDiffMissingNotice(missingNavNotice.reason)}
            </span>
            {(missingNavNotice.reason === "committed" ||
              missingNavNotice.reason === "uncommitted") && (
              <button
                type="button"
                className="wt-link-btn"
                data-diff-view-all-changes
                onClick={() => {
                  setMissingNavNotice(null);
                  setScope("all");
                }}
              >
                {missingNavNotice.reason === "committed"
                  ? "View in All changes"
                  : "Check All changes"}
              </button>
            )}
            <button
              type="button"
              className="wt-icon-btn wt-banner-dismiss"
              aria-label="dismiss missing file notice"
              onClick={() => setMissingNavNotice(null)}
            >
              ×
            </button>
          </div>
        )}

        {!hasWorktree ? (
          <div className="wt-empty" data-diff-clean>
            This thread has no git worktree (read-only or non-git project).
          </div>
        ) : diffError !== null ? (
          <div className="wt-empty wt-empty-err">{diffError}</div>
        ) : loadingDiff && (diff === null || loadedScope !== scope) ? (
          <div className="wt-empty">Loading worktree diff…</div>
        ) : parsedFiles.length === 0 ? (
          <div className="wt-empty" data-diff-clean>
            {scope === "all" ? (
              diff?.base_unavailable ? (
                <span>
                  No uncommitted changes found (base branch comparison is unavailable).
                </span>
              ) : (
                <span>No changes relative to {baseRefDisplay} — worktree matches base.</span>
              )
            ) : (
              <>
                <span>Working tree clean — no staged, unstaged, or untracked changes.</span>
                {allCount !== undefined && allCount > 0 && (
                  <button
                    type="button"
                    className="wt-link-btn"
                    onClick={() => setScope("all")}
                  >
                    View {allCount} committed {allCount === 1 ? "file" : "files"} in All changes
                  </button>
                )}
              </>
            )}
          </div>
        ) : (
          <DiffViewer
            threadId={thread.id}
            files={parsedFiles}
            viewMode={viewMode}
            wrapLines={wrapLines}
            scope={scope}
            loadedScope={loadedScope}
            loading={loadingDiff}
            diffGeneration={diffGeneration}
            navRequest={navRequest}
            scrollContainerRef={bodyScrollRef}
            truncated={diff?.truncated === true}
            onAsk={onAskCode}
            fetchContext={fetchContext}
          />
        )}
      </div>

      {/* Compact Footer */}
      {hasWorktree && (
        <footer className="wt-footer" data-wt-footer>
          {commitOpen && (
            <div className="wt-commit-row" data-wt-commit-form>
              <input
                ref={commitInputRef}
                className="input wt-commit-input"
                data-git-commit-message
                placeholder="Commit message — stays in this worktree"
                value={commitMsg}
                onChange={(e) => setCommitMsg(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && !e.shiftKey && commitMsg.trim() !== "") {
                    e.preventDefault();
                    void commit();
                  } else if (e.key === "Escape") {
                    e.preventDefault();
                    setCommitOpen(false);
                  }
                }}
              />
              <button
                type="button"
                className="btn btn-primary wt-btn-sm"
                data-git-commit
                disabled={busy !== null || commitMsg.trim() === ""}
                title="Commit every change in this worktree (does not push)"
                onClick={() => void commit()}
              >
                {busy === "commit" ? "Committing…" : "Commit"}
              </button>
              <button
                type="button"
                className="wt-icon-btn"
                aria-label="cancel commit"
                onClick={() => setCommitOpen(false)}
              >
                ×
              </button>
            </div>
          )}

          <div className="wt-footer-actions">
            <button
              type="button"
              className={"btn wt-btn-sm" + (commitOpen ? " active" : " btn-primary")}
              data-git-commit-toggle
              disabled={busy !== null}
              title="Stage and commit all worktree changes locally (does not push)"
              onClick={() => setCommitOpen((o) => !o)}
            >
              Commit…
            </button>

            <button
              type="button"
              className="btn wt-btn-sm"
              data-update-from-base
              disabled={busy !== null}
              title={`Merge ${thread.base_branch} into this worktree (conflicts are left for you)`}
              onClick={() => void act("update-from-base")}
            >
              {busy === "update-from-base" ? "Merging…" : `Update from ${thread.base_branch}`}
            </button>

            <button
              type="button"
              className="btn wt-btn-sm"
              data-merge-to-base
              disabled={busy !== null}
              title={`Merge ${thread.branch} into ${thread.base_branch} in the primary tree (aborts on conflict; not a push)`}
              onClick={() => void act("merge-to-base")}
            >
              {busy === "merge-to-base" ? "Merging…" : `Merge to ${thread.base_branch}`}
            </button>

            <div className="wt-publish-wrap" ref={publishRef}>
              <button
                type="button"
                className={"btn wt-btn-sm" + (publishOpen ? " active" : "")}
                data-git-publish-toggle
                aria-haspopup="menu"
                aria-expanded={publishOpen}
                disabled={busy !== null}
                onClick={() => setPublishOpen((o) => !o)}
              >
                {busy === "push-branch"
                  ? "Pushing…"
                  : busy === "open-pull-request"
                    ? "Opening PR…"
                    : "Publish ▾"}
              </button>

              {publishOpen && (
                <div className="wt-publish-menu" role="menu" data-git-publish-menu>
                  <button
                    type="button"
                    role="menuitem"
                    className="wt-publish-item"
                    data-push-branch
                    disabled={busy !== null}
                    title={`Push ${thread.branch} to origin without opening a PR (never force-pushes)`}
                    onClick={() => void act("push-branch")}
                  >
                    Push branch
                  </button>
                  <button
                    type="button"
                    role="menuitem"
                    className="wt-publish-item"
                    data-open-pull-request
                    disabled={busy !== null}
                    title={`Push ${thread.branch} and open a pull request into ${thread.base_branch}`}
                    onClick={() => void act("open-pull-request")}
                  >
                    Open pull request
                  </button>
                  {bridge?.openPath && (
                    <>
                      <div className="wt-publish-sep" role="separator" />
                      <button
                        type="button"
                        role="menuitem"
                        className="wt-publish-item"
                        data-open-folder
                        title="Open worktree in OS file manager"
                        onClick={() => void openFolder()}
                      >
                        Open folder
                      </button>
                    </>
                  )}
                </div>
              )}
            </div>
          </div>
        </footer>
      )}
    </div>
  );
}

// Re-export DiffCard alias for backward compatibility with any external import.
export const DiffCard = memo(function DiffCard({
  threadId,
  nonce,
}: {
  threadId: string;
  nonce: string;
}) {
  const [diff, setDiff] = useState<Diff | null>(null);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    const ac = new AbortController();
    void api
      .threadDiff(threadId, { signal: ac.signal, scope: "all" })
      .then((d) => {
        if (!ac.signal.aborted) setDiff(d);
      })
      .catch((e) => {
        if (!ac.signal.aborted && !isAbortError(e)) {
          setError(e instanceof Error ? e.message : String(e));
        }
      });
    return () => ac.abort();
  }, [threadId, nonce]);
  const files = useMemo(
    () => (diff?.files ? parseStructuredDiffFiles(diff.files) : []),
    [diff],
  );
  if (error) return <div className="meta">{error}</div>;
  if (!diff) return <div className="meta">loading…</div>;
  return <DiffViewer threadId={threadId} files={files} viewMode="unified" scope="all" />;
});
