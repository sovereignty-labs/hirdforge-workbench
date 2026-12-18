import { memo, useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  isAbortError,
  type DiffContextLine,
  type DiffContextResponse,
  type DiffScope,
} from "./api";
import {
  detectLanguage,
  mergeTokensWithInlineSpans,
  tokenizeLine,
  type HighlightSegment,
  type SyntaxLanguage,
} from "./syntaxTokens";
import {
  buildSplitRows,
  computeGapBeforeHunk,
  type DiffFile,
  type DiffHunk,
  type DiffLine,
  type HunkGap,
} from "./unifiedDiff";

import {
  insertReferenceIntoDraft,
  type DiffNavigationRequest,
} from "./gitPanelShared";
export { insertReferenceIntoDraft };

export const LARGE_FILE_DIFF_LINE_THRESHOLD = 400;
export const CONTEXT_EXPAND_CHUNK_LINES = 200;

export function shouldAutoCollapseFile(file: DiffFile): boolean {
  return file.totalDiffLines > LARGE_FILE_DIFF_LINE_THRESHOLD;
}

export function formatAskReference(
  filePath: string,
  range?: { start: number; end: number },
): string {
  if (range && range.start > 0) {
    const end = Math.max(range.start, range.end);
    return range.start === end
      ? `@${filePath}:${range.start} `
      : `@${filePath}:${range.start}-${end} `;
  }
  return `@${filePath} `;
}

export function shouldHandleDiffNavKey(ev: {
  key: string;
  ctrlKey?: boolean;
  metaKey?: boolean;
  altKey?: boolean;
  target?: { tagName?: string; isContentEditable?: boolean } | null;
}): "next" | "prev" | null {
  if (ev.ctrlKey || ev.metaKey || ev.altKey) return null;
  const tag = ev.target?.tagName?.toUpperCase();
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return null;
  if (ev.target?.isContentEditable) return null;
  if (ev.key === "j") return "next";
  if (ev.key === "k") return "prev";
  return null;
}

export function nextFileIndex(
  current: number,
  direction: "next" | "prev",
  total: number,
): number {
  if (total <= 0) return -1;
  if (current < 0) return direction === "next" ? 0 : total - 1;
  if (direction === "next") return Math.min(total - 1, current + 1);
  return Math.max(0, current - 1);
}

export function hunkAskRange(hunk: DiffHunk): { start: number; end: number } | undefined {
  if (hunk.newStart <= 0) return undefined;
  const count = Math.max(1, hunk.newCount);
  return { start: hunk.newStart, end: hunk.newStart + count - 1 };
}

/**
 * Locates the nearest scrollable ancestor for a diff file card, preferring
 * GitPanel's `.wt-body` / `[data-diff-card]` review body when present.
 */
export function findScrollableDiffContainer(
  node: HTMLElement | null | undefined,
): HTMLElement | null {
  let cur = node?.parentElement ?? null;
  while (cur) {
    if (
      cur.hasAttribute?.("data-diff-card") ||
      cur.classList?.contains?.("wt-body") ||
      cur.classList?.contains?.("wt-diff-scroll")
    ) {
      return cur;
    }
    if (
      typeof window !== "undefined" &&
      typeof window.getComputedStyle === "function"
    ) {
      try {
        const overflowY = window.getComputedStyle(cur).overflowY;
        if (
          overflowY === "auto" ||
          overflowY === "scroll" ||
          overflowY === "overlay"
        ) {
          return cur;
        }
      } catch {
        // Synthetic DOM elements may not support getComputedStyle.
      }
    }
    if (
      typeof cur.scrollHeight === "number" &&
      typeof cur.clientHeight === "number" &&
      cur.scrollHeight > cur.clientHeight + 1
    ) {
      return cur;
    }
    cur = cur.parentElement ?? null;
  }
  return null;
}

/**
 * Scrolls a target diff card reliably into view inside its scroll container:
 * 1. Invokes instant `scrollIntoView({ block: "start", behavior: "auto" })`
 *    (avoiding `"smooth"` animations that can be dropped/interrupted during
 *    re-renders or RAF ticks);
 * 2. Computes and applies explicit `scrollTop` positioning on the actual scroll
 *    container using `getBoundingClientRect()` (accounting for top padding and
 *    clamping to `[0, maxScroll]`), so both the file header AND hunks land
 *    reliably in view across scope switches and alternating receipt chips.
 */
export function scrollDiffCardIntoView(
  node: HTMLElement,
  scrollContainer?: HTMLElement | null,
): void {
  if (typeof node.scrollIntoView === "function") {
    node.scrollIntoView({ behavior: "auto", block: "start", inline: "nearest" });
  }
  const container = scrollContainer ?? findScrollableDiffContainer(node);
  if (!container) return;
  const containerRect =
    typeof container.getBoundingClientRect === "function"
      ? container.getBoundingClientRect()
      : null;
  const nodeRect =
    typeof node.getBoundingClientRect === "function"
      ? node.getBoundingClientRect()
      : null;
  if (!containerRect || !nodeRect) return;
  const maxScroll = Math.max(
    0,
    (container.scrollHeight ?? 0) - (container.clientHeight ?? 0),
  );
  if (maxScroll <= 0) return;

  let padTop = 0;
  if (
    typeof window !== "undefined" &&
    typeof window.getComputedStyle === "function"
  ) {
    try {
      const parsed = Number.parseFloat(
        window.getComputedStyle(container).paddingTop || "0",
      );
      if (Number.isFinite(parsed) && parsed > 0) padTop = parsed;
    } catch {
      padTop = 0;
    }
  }

  const currentTop =
    typeof container.scrollTop === "number" ? container.scrollTop : 0;
  const delta = nodeRect.top - containerRect.top - padTop;
  const nextTop = Math.max(0, Math.min(maxScroll, currentTop + delta));
  if (Math.abs(nextTop - currentTop) > 0.5) {
    container.scrollTop = nextTop;
  }
}

function statusLabel(status: DiffFile["status"]): string {
  switch (status) {
    case "A":
      return "Added";
    case "D":
      return "Deleted";
    case "R":
      return "Renamed";
    case "?":
      return "Untracked";
    default:
      return "Modified";
  }
}

function statusClass(status: DiffFile["status"]): string {
  switch (status) {
    case "A":
      return "dv-st-A";
    case "D":
      return "dv-st-D";
    case "R":
      return "dv-st-R";
    case "?":
      return "dv-st-Q";
    default:
      return "dv-st-M";
  }
}

function renderSegments(
  segments: HighlightSegment[],
  kind: DiffLine["kind"],
): React.ReactNode {
  if (segments.length === 0) return "\u00A0";
  const inlineCls = kind === "add" ? "dv-inline-add" : kind === "del" ? "dv-inline-del" : "";
  return segments.map((seg, idx) => {
    const tokCls = seg.kind !== "plain" ? `tok-${seg.kind}` : undefined;
    if (seg.changed && inlineCls) {
      return (
        <mark key={idx} className={tokCls ? `${inlineCls} ${tokCls}` : inlineCls}>
          {seg.text}
        </mark>
      );
    }
    if (tokCls) {
      return (
        <span key={idx} className={tokCls}>
          {seg.text}
        </span>
      );
    }
    return seg.text;
  });
}

export interface ExpandedGapState {
  lines: DiffContextLine[];
  oldStart: number | null;
  remainingStart: number;
  remainingEnd: number;
  loading: boolean;
  error: string | null;
  /** True when the failure is a terminal source error (404/415/422, binary, non-UTF-8, missing blob) so expand stays disabled. */
  unavailable?: boolean;
}

const TERMINAL_CONTEXT_STATUSES = new Set([400, 403, 404, 410, 415, 422]);
const TERMINAL_CONTEXT_MSG_RE =
  /binary|non-utf-?8|not found|not a regular file|escapes worktree|\.git|not allowed|unavailable|missing blob|does not exist in index|invalid object name/i;

export function isTerminalContextError(err: unknown): boolean {
  if (err && typeof err === "object" && "status" in err) {
    const status = (err as { status?: unknown }).status;
    if (typeof status === "number") {
      if (TERMINAL_CONTEXT_STATUSES.has(status)) return true;
      if (status >= 500 || status === 408 || status === 429) return false;
    }
  }
  const msg = err instanceof Error ? err.message : String(err ?? "");
  return TERMINAL_CONTEXT_MSG_RE.test(msg);
}

const EMPTY_GAPS: Record<string, ExpandedGapState> = {};

function makeContextEpochKey(epoch: {
  threadId: string;
  scope: DiffScope;
  diffGeneration: number;
}): string {
  return `${epoch.threadId}:${epoch.scope}:${epoch.diffGeneration}`;
}

export type ContextLoaderFn = (
  params: { file: string; start: number; end: number; section?: string },
  opts?: { signal?: AbortSignal },
) => Promise<DiffContextResponse>;

export interface ContextExpansionController {
  getState: () => Record<string, ExpandedGapState>;
  getEpochKey: () => string;
  reset: (epoch: { threadId: string; scope: DiffScope; diffGeneration: number }) => void;
  expand: (
    filePath: string,
    section: DiffFile["section"],
    gapKey: string,
    gap: HunkGap,
    loader: ContextLoaderFn,
  ) => Promise<void>;
  dispose: () => void;
}

/**
 * Stateful context-expansion controller shared by DiffViewer and behavioral tests.
 * Aborts all in-flight fetches and clears expanded state whenever thread, scope,
 * or diffGeneration changes, dropping any late pre-refresh responses cleanly.
 */
export function createContextExpansionController(
  initialEpoch: { threadId: string; scope: DiffScope; diffGeneration: number },
  onChange?: (next: { epochKey: string; gaps: Record<string, ExpandedGapState> }) => void,
): ContextExpansionController {
  let state: Record<string, ExpandedGapState> = EMPTY_GAPS;
  let epoch = { ...initialEpoch };
  let epochKey = makeContextEpochKey(epoch);
  const aborts = new Map<string, AbortController>();

  const emit = (next: Record<string, ExpandedGapState>): void => {
    state = next;
    onChange?.({ epochKey, gaps: next });
  };

  const abortAll = (): void => {
    for (const ac of aborts.values()) ac.abort();
    aborts.clear();
  };

  return {
    getState: () => state,
    getEpochKey: () => epochKey,
    reset: (nextEpoch) => {
      const nextKey = makeContextEpochKey(nextEpoch);
      epoch = { ...nextEpoch };
      epochKey = nextKey;
      abortAll();
      emit(EMPTY_GAPS);
    },
    expand: async (filePath, section, gapKey, gap, loader) => {
      if (state[gapKey]?.unavailable) return;
      aborts.get(gapKey)?.abort();
      const ac = new AbortController();
      aborts.set(gapKey, ac);

      const reqEpochKey = epochKey;
      const reqStart = gap.newStart;
      const reqEnd = Math.min(gap.newEnd, gap.newStart + CONTEXT_EXPAND_CHUNK_LINES - 1);

      const isStale = (): boolean =>
        ac.signal.aborted || epochKey !== reqEpochKey;

      const existing = state[gapKey];
      emit({
        ...state,
        [gapKey]: {
          lines: existing?.lines ?? [],
          oldStart: existing?.oldStart ?? gap.oldStart,
          remainingStart: reqStart,
          remainingEnd: gap.newEnd,
          loading: true,
          error: null,
          unavailable: false,
        },
      });

      try {
        const res = await loader(
          {
            file: filePath,
            start: reqStart,
            end: reqEnd,
            ...(section ? { section } : {}),
          },
          { signal: ac.signal },
        );
        if (isStale()) return;
        aborts.delete(gapKey);
        const cur = state[gapKey];
        const prevLines = cur?.lines ?? [];
        const merged = [...prevLines, ...res.lines];
        const nextStart =
          res.lines.length > 0
            ? res.lines[res.lines.length - 1]!.line + 1
            : gap.newEnd + 1;
        emit({
          ...state,
          [gapKey]: {
            lines: merged,
            oldStart: cur?.oldStart ?? gap.oldStart,
            remainingStart: nextStart,
            remainingEnd: gap.newEnd,
            loading: false,
            error: null,
            unavailable: false,
          },
        });
      } catch (err) {
        if (isStale() || isAbortError(err)) return;
        aborts.delete(gapKey);
        const cur = state[gapKey];
        emit({
          ...state,
          [gapKey]: {
            lines: cur?.lines ?? [],
            oldStart: cur?.oldStart ?? gap.oldStart,
            remainingStart: reqStart,
            remainingEnd: gap.newEnd,
            loading: false,
            error: err instanceof Error ? err.message : String(err),
            unavailable: isTerminalContextError(err),
          },
        });
      }
    },
    dispose: () => {
      abortAll();
    },
  };
}

const ContextLinesBlock = memo(function ContextLinesBlock({
  lines,
  oldStart,
  lang,
  viewMode,
}: {
  lines: DiffContextLine[];
  oldStart: number | null;
  lang: SyntaxLanguage;
  viewMode: "unified" | "split";
}) {
  const tokenized = useMemo(
    () =>
      lines.map((ln) => ({
        ln,
        segs: mergeTokensWithInlineSpans(tokenizeLine(ln.text, lang)),
      })),
    [lines, lang],
  );

  if (viewMode === "split") {
    return (
      <div className="dv-split-table" data-diff-expanded-context>
        {tokenized.map(({ ln, segs }, idx) => {
          const oldNum = oldStart !== null ? oldStart + idx : null;
          return (
            <div key={ln.line} className="dv-split-row dv-row-ctx dv-row-expanded">
              <div className="dv-split-cell dv-cell-ctx">
                <span className="dv-ln">{oldNum ?? ""}</span>
                <span className="dv-sign"> </span>
                <span className="dv-code">{renderSegments(segs, "ctx")}</span>
              </div>
              <div className="dv-split-cell dv-cell-ctx">
                <span className="dv-ln">{ln.line}</span>
                <span className="dv-sign"> </span>
                <span className="dv-code">{renderSegments(segs, "ctx")}</span>
              </div>
            </div>
          );
        })}
      </div>
    );
  }

  return (
    <div className="dv-unified-table" data-diff-expanded-context>
      {tokenized.map(({ ln, segs }, idx) => {
        const oldNum = oldStart !== null ? oldStart + idx : null;
        return (
          <div key={ln.line} className="dv-line dv-line-ctx dv-row-expanded">
            <span className="dv-ln">{oldNum ?? ""}</span>
            <span className="dv-ln">{ln.line}</span>
            <span className="dv-sign"> </span>
            <span className="dv-code">{renderSegments(segs, "ctx")}</span>
          </div>
        );
      })}
    </div>
  );
});

const DiffHunkView = memo(function DiffHunkView({
  filePath,
  hunk,
  lang,
  viewMode,
  onAsk,
}: {
  filePath: string;
  hunk: DiffHunk;
  lang: SyntaxLanguage;
  viewMode: "unified" | "split";
  onAsk?: (reference: string) => void;
}) {
  // Tokenize visible hunk lines lazily and memoize per hunk + language.
  const lineSegments = useMemo(
    () =>
      hunk.lines.map((line) =>
        mergeTokensWithInlineSpans(tokenizeLine(line.text, lang), line.spans),
      ),
    [hunk, lang],
  );

  const splitRows = useMemo(
    () => (viewMode === "split" ? buildSplitRows(hunk) : null),
    [hunk, viewMode],
  );

  // Map DiffLine object identity to precomputed segments for Split view lookup.
  const segByLine = useMemo(() => {
    const map = new Map<DiffLine, HighlightSegment[]>();
    for (let i = 0; i < hunk.lines.length; i++) {
      map.set(hunk.lines[i]!, lineSegments[i]!);
    }
    return map;
  }, [hunk, lineSegments]);

  const askRange = hunkAskRange(hunk);

  return (
    <div className="dv-hunk" data-diff-hunk>
      <div className="dv-hunk-head">
        <span className="dv-hunk-meta mono">
          <span className="dv-hunk-range">
            @@ -{hunk.oldStart},{hunk.oldCount} +{hunk.newStart},{hunk.newCount} @@
          </span>
          {hunk.contextHeading && (
            <span className="dv-hunk-ctx">{hunk.contextHeading}</span>
          )}
        </span>
        {onAsk && (
          <button
            type="button"
            className="dv-ask-btn dv-ask-hunk"
            data-diff-ask-hunk
            title={`Ask about ${formatAskReference(filePath, askRange).trim()}`}
            onMouseDown={(ev) => ev.preventDefault()}
            onClick={() => onAsk(formatAskReference(filePath, askRange))}
          >
            Ask ↗
          </button>
        )}
      </div>

      {viewMode === "split" && splitRows ? (
        <div className="dv-split-table" data-diff-split-table>
          {splitRows.map((row, idx) => {
            const left = row.left;
            const right = row.right;
            const leftCls = left
              ? left.kind === "del"
                ? "dv-cell-del"
                : "dv-cell-ctx"
              : "dv-split-empty";
            const rightCls = right
              ? right.kind === "add"
                ? "dv-cell-add"
                : "dv-cell-ctx"
              : "dv-split-empty";
            return (
              <div key={idx} className="dv-split-row">
                <div className={`dv-split-cell ${leftCls}`}>
                  <span className="dv-ln">{left?.oldLine ?? ""}</span>
                  <span className="dv-sign">
                    {left ? (left.kind === "del" ? "-" : " ") : ""}
                  </span>
                  <span className="dv-code">
                    {left ? renderSegments(segByLine.get(left) ?? [], left.kind) : "\u00A0"}
                  </span>
                </div>
                <div className={`dv-split-cell ${rightCls}`}>
                  <span className="dv-ln">{right?.newLine ?? ""}</span>
                  <span className="dv-sign">
                    {right ? (right.kind === "add" ? "+" : " ") : ""}
                  </span>
                  <span className="dv-code">
                    {right ? renderSegments(segByLine.get(right) ?? [], right.kind) : "\u00A0"}
                  </span>
                </div>
              </div>
            );
          })}
        </div>
      ) : (
        <div className="dv-unified-table" data-diff-unified-table>
          {hunk.lines.map((line, idx) => (
            <div key={idx} className={`dv-line dv-line-${line.kind}`}>
              <span className="dv-ln">{line.oldLine ?? ""}</span>
              <span className="dv-ln">{line.newLine ?? ""}</span>
              <span className="dv-sign">
                {line.kind === "add" ? "+" : line.kind === "del" ? "-" : " "}
              </span>
              <span className="dv-code">
                {renderSegments(lineSegments[idx] ?? [], line.kind)}
              </span>
            </div>
          ))}
        </div>
      )}
    </div>
  );
});

const DiffFileCard = memo(function DiffFileCard({
  file,
  scope,
  viewMode,
  collapsed,
  autoCollapsed,
  active,
  onToggleCollapse,
  onAsk,
  onExpandContext,
  expandedGaps,
  cardRef,
}: {
  file: DiffFile;
  scope: DiffScope;
  viewMode: "unified" | "split";
  collapsed: boolean;
  autoCollapsed: boolean;
  active: boolean;
  onToggleCollapse: (fileId: string) => void;
  onAsk?: (reference: string) => void;
  onExpandContext: (
    filePath: string,
    section: DiffFile["section"],
    gapKey: string,
    gap: HunkGap,
  ) => void;
  expandedGaps: Record<string, ExpandedGapState>;
  cardRef?: (el: HTMLElement | null) => void;
}) {
  const [copied, setCopied] = useState(false);
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  useEffect(
    () => () => {
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
    },
    [],
  );

  const lang = useMemo(() => detectLanguage(file.path), [file.path]);

  const copyPath = useCallback(
    (ev: React.MouseEvent) => {
      ev.stopPropagation();
      if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
        void navigator.clipboard.writeText(file.path);
      }
      setCopied(true);
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
      copyTimerRef.current = setTimeout(() => setCopied(false), 1400);
    },
    [file.path],
  );

  return (
    <section
      ref={cardRef}
      className={"dv-file" + (active ? " dv-file-active" : "")}
      data-diff-file={file.path}
      data-diff-file-active={active ? "true" : undefined}
      data-diff-file-collapsed={collapsed ? "true" : "false"}
    >
      <div className="dv-file-head">
        <button
          type="button"
          className="dv-file-toggle"
          data-diff-file-toggle
          aria-expanded={!collapsed}
          title={collapsed ? `Expand ${file.path}` : `Collapse ${file.path}`}
          onClick={() => onToggleCollapse(file.id)}
        >
          <span className="dv-chevron" aria-hidden="true">
            {collapsed ? "▸" : "▾"}
          </span>
          <span
            className={`dv-status ${statusClass(file.status)}`}
            title={statusLabel(file.status)}
            data-diff-file-status={file.status}
          >
            {file.status}
          </span>
          <span className="dv-path mono" title={file.oldPath ? `${file.oldPath} → ${file.path}` : file.path}>
            {file.oldPath ? (
              <>
                <span className="dv-path-old">{file.oldPath}</span>
                <span className="dv-path-arrow"> → </span>
                <span>{file.path}</span>
              </>
            ) : (
              file.path
            )}
          </span>
        </button>

        <div className="dv-file-meta">
          {scope === "uncommitted" && file.section && (
            <span className="dv-section-pill" data-diff-section-pill={file.section}>
              {file.section}
            </span>
          )}
          <button
            type="button"
            className="dv-icon-btn"
            data-diff-copy-path
            title={copied ? "Copied path" : `Copy ${file.path}`}
            aria-label={`Copy path ${file.path}`}
            onClick={copyPath}
          >
            {copied ? "✓" : "⎘"}
          </button>
          <span className="dv-stats mono" data-diff-stats>
            {file.binary ? (
              <span className="dv-stat-bin">BIN</span>
            ) : (
              <>
                {file.additions > 0 && (
                  <span className="dv-stat-add">+{file.additions}</span>
                )}
                {file.deletions > 0 && (
                  <span className="dv-stat-del">−{file.deletions}</span>
                )}
                {file.additions === 0 && file.deletions === 0 && (
                  <span className="dv-stat-zero">0</span>
                )}
              </>
            )}
          </span>
          {onAsk && (
            <button
              type="button"
              className="dv-ask-btn"
              data-diff-ask-file
              title={`Ask about @${file.path}`}
              onMouseDown={(ev) => ev.preventDefault()}
              onClick={(ev) => {
                ev.stopPropagation();
                onAsk(formatAskReference(file.path));
              }}
            >
              Ask ↗
            </button>
          )}
        </div>
      </div>

      {collapsed ? (
        autoCollapsed ? (
          <div className="dv-collapsed-note" data-diff-auto-collapsed>
            <span>Large diff ({file.totalDiffLines} lines) auto-collapsed.</span>
            <button
              type="button"
              className="dv-expand-inline-btn"
              data-diff-expand-file
              onClick={() => onToggleCollapse(file.id)}
            >
              Expand file
            </button>
          </div>
        ) : null
      ) : (
        <div className="dv-file-body">
          {file.binary ? (
            <div className="dv-notice" data-diff-binary>
              Binary file changed — inline preview unavailable.
            </div>
          ) : file.hunks.length === 0 ? (
            <div className="dv-notice">
              {file.status === "R"
                ? "File renamed with no content changes."
                : file.truncated
                  ? "File diff omitted due to size cap."
                  : "No textual diff hunks (empty file or mode change)."}
            </div>
          ) : (
            file.hunks.map((hunk, hunkIdx) => {
              const gap = computeGapBeforeHunk(file, hunkIdx);
              const gapKey = `${file.id}:${hunkIdx}`;
              const gapState = expandedGaps[gapKey];
              const remaining = gapState
                ? Math.max(0, gapState.remainingEnd - gapState.remainingStart + 1)
                : (gap?.count ?? 0);
              const nextGap: HunkGap | null =
                gap && remaining > 0
                  ? {
                      newStart: gapState ? gapState.remainingStart : gap.newStart,
                      newEnd: gapState ? gapState.remainingEnd : gap.newEnd,
                      oldStart:
                        gap.oldStart !== null
                          ? gap.oldStart +
                            ((gapState ? gapState.remainingStart : gap.newStart) - gap.newStart)
                          : null,
                      count: remaining,
                    }
                  : null;

              return (
                <div key={hunkIdx} className="dv-hunk-wrap">
                  {gapState && gapState.lines.length > 0 && (
                    <ContextLinesBlock
                      lines={gapState.lines}
                      oldStart={gapState.oldStart}
                      lang={lang}
                      viewMode={viewMode}
                    />
                  )}
                  {nextGap && (
                    <button
                      type="button"
                      className="dv-gap-bar"
                      data-diff-expand-context
                      disabled={
                        gapState?.loading === true ||
                        gapState?.unavailable === true
                      }
                      onClick={() =>
                        onExpandContext(file.path, file.section, gapKey, nextGap)
                      }
                    >
                      {gapState?.loading
                        ? "Loading unchanged lines…"
                        : gapState?.unavailable
                          ? "Context unavailable"
                          : nextGap.count > CONTEXT_EXPAND_CHUNK_LINES
                            ? `↕ Show ${CONTEXT_EXPAND_CHUNK_LINES} of ${nextGap.count} unchanged lines`
                            : `↕ Show ${nextGap.count} unchanged ${nextGap.count === 1 ? "line" : "lines"}`}
                    </button>
                  )}
                  {gapState?.error && (
                    <div className="dv-notice dv-notice-err" data-diff-context-error>
                      {gapState.error}
                    </div>
                  )}
                  <DiffHunkView
                    filePath={file.path}
                    hunk={hunk}
                    lang={lang}
                    viewMode={viewMode}
                    onAsk={onAsk}
                  />
                </div>
              );
            })
          )}
          {file.truncated && (
            <div className="dv-notice" data-diff-truncated>
              Diff truncated to protect browser &amp; server memory.
            </div>
          )}
        </div>
      )}
    </section>
  );
});

export interface DiffViewerProps {
  threadId: string;
  files: DiffFile[];
  viewMode: "unified" | "split";
  wrapLines?: boolean;
  scope: DiffScope;
  /** Scope of the currently loaded `files` payload; defaults to `scope` for standalone callers. */
  loadedScope?: DiffScope | null;
  /** True while the parent panel is still fetching a diff for the active scope. */
  loading?: boolean;
  /** Monotonic counter bumped on every accepted diff refresh; clears expanded context and drops late responses. */
  diffGeneration?: number;
  /** Explicit receipt navigation request: set `file` to expand/focus or omit `file` to clear highlight. */
  navRequest?: DiffNavigationRequest | null;
  /** Optional ref to the actual scroll container (e.g. GitPanel's `.wt-body`). */
  scrollContainerRef?: React.RefObject<HTMLElement | null>;
  truncated?: boolean;
  onAsk?: (reference: string) => void;
  fetchContext?: (
    params: { file: string; start: number; end: number; section?: string },
    opts?: { signal?: AbortSignal },
  ) => Promise<DiffContextResponse>;
}

interface DiffFileGroup {
  attr?: "staged" | "unstaged" | "untracked";
  entries: { file: DiffFile; index: number }[];
}

function groupDiffFilesForSurface(
  files: DiffFile[],
  scope: DiffScope,
): DiffFileGroup[] {
  if (scope === "uncommitted") {
    const staged: { file: DiffFile; index: number }[] = [];
    const unstaged: { file: DiffFile; index: number }[] = [];
    const untracked: { file: DiffFile; index: number }[] = [];
    const other: { file: DiffFile; index: number }[] = [];
    files.forEach((file, index) => {
      if (file.section === "staged") staged.push({ file, index });
      else if (file.section === "unstaged") unstaged.push({ file, index });
      else if (file.section === "untracked" || file.status === "?") untracked.push({ file, index });
      else other.push({ file, index });
    });
    const groups: DiffFileGroup[] = [];
    if (staged.length > 0) groups.push({ attr: "staged", entries: staged });
    if (unstaged.length > 0) groups.push({ attr: "unstaged", entries: unstaged });
    if (untracked.length > 0) groups.push({ attr: "untracked", entries: untracked });
    if (other.length > 0) groups.push({ entries: other });
    return groups;
  }

  // scope="all": keep tracked files unwrapped and group untracked files under
  // a single [data-diff-untracked] container for E2E & strict-locator compatibility.
  const tracked: { file: DiffFile; index: number }[] = [];
  const untracked: { file: DiffFile; index: number }[] = [];
  files.forEach((file, index) => {
    if (file.status === "?" || file.section === "untracked") {
      untracked.push({ file, index });
    } else {
      tracked.push({ file, index });
    }
  });
  const groups: DiffFileGroup[] = [];
  if (tracked.length > 0) groups.push({ entries: tracked });
  if (untracked.length > 0) groups.push({ attr: "untracked", entries: untracked });
  return groups;
}

export const DiffViewer = memo(function DiffViewer({
  threadId,
  files,
  viewMode,
  wrapLines = false,
  scope,
  loadedScope = scope,
  loading = false,
  diffGeneration = 0,
  navRequest = null,
  scrollContainerRef,
  truncated = false,
  onAsk,
  fetchContext,
}: DiffViewerProps) {
  const epochKey = makeContextEpochKey({ threadId, scope, diffGeneration });
  const [collapsedOverrides, setCollapsedOverrides] = useState<Record<string, boolean>>({});
  const [expandedState, setExpandedState] = useState<{
    epochKey: string;
    gaps: Record<string, ExpandedGapState>;
  }>(() => ({ epochKey, gaps: EMPTY_GAPS }));
  const [activeIdx, setActiveIdx] = useState<number>(-1);
  const cardRefs = useRef<Map<string, HTMLElement>>(new Map());
  const ctxControllerRef = useRef<ContextExpansionController | null>(null);
  if (ctxControllerRef.current === null) {
    ctxControllerRef.current = createContextExpansionController(
      { threadId, scope, diffGeneration },
      (next) => setExpandedState(next),
    );
  }

  // Synchronously gate expanded gaps by current epochKey so changing threadId,
  // scope, or diffGeneration NEVER renders even one frame with stale context!
  const activeExpandedGaps =
    expandedState.epochKey === epochKey ? expandedState.gaps : EMPTY_GAPS;

  // Reset collapse overrides and scroll nonce tracking on thread/scope switch.
  useEffect(() => {
    setCollapsedOverrides((prev) =>
      Object.keys(prev).length === 0 ? prev : {},
    );
    setActiveIdx(-1);
    handledFocusNonceRef.current = 0;
  }, [threadId, scope]);

  // B6: Handle explicit receipt navigation requests.
  // - `navRequest.file` omitted: clear any prior focused-file highlight.
  // - `navRequest.file` set: wait until the active scope has finished loading
  //   (`!loading && loadedScope === scope`), the target file is present in
  //   `files`, its DOM card is mounted/connected, and it is expanded (not
  //   collapsed), then schedule a cancelable RAF scroll so rapid chip switching
  //   and cross-scope transitions always land cleanly on the latest clicked file.
  const navReady = !loading && loadedScope === scope;
  const handledFocusNonceRef = useRef(0);
  useEffect(() => {
    if (!navRequest || navRequest.nonce === handledFocusNonceRef.current) return;
    const targetPath = navRequest.file?.trim();
    if (!targetPath) {
      handledFocusNonceRef.current = navRequest.nonce;
      setActiveIdx(-1);
      return;
    }
    if (!navReady) return;
    const idx = files.findIndex((f) => f.path === targetPath);
    if (idx < 0) return;
    const target = files[idx]!;
    const isCollapsed =
      collapsedOverrides[target.id] ?? shouldAutoCollapseFile(target);
    if (isCollapsed) {
      // Expand first and wait for the committed expanded card before settling
      // and scrolling into view.
      setCollapsedOverrides((prev) => ({ ...prev, [target.id]: false }));
      setActiveIdx(idx);
      return;
    }
    const el = cardRefs.current.get(target.id);
    if (!el || !el.isConnected) return;

    setActiveIdx(idx);

    let cancelled = false;
    let rafId: number | null = null;
    const runScroll = (): void => {
      if (cancelled) return;
      const node = cardRefs.current.get(target.id);
      if (!node || !node.isConnected) return;
      handledFocusNonceRef.current = navRequest.nonce;
      scrollDiffCardIntoView(node, scrollContainerRef?.current ?? null);
    };

    if (typeof requestAnimationFrame === "function") {
      rafId = requestAnimationFrame(runScroll);
    } else {
      runScroll();
    }

    return () => {
      cancelled = true;
      if (rafId !== null && typeof cancelAnimationFrame === "function") {
        cancelAnimationFrame(rafId);
      }
    };
  }, [navRequest, files, navReady, collapsedOverrides, diffGeneration, scrollContainerRef]);

  // Abort all in-flight context requests and synchronize controller epoch on change.
  useEffect(() => {
    ctxControllerRef.current?.reset({ threadId, scope, diffGeneration });
  }, [threadId, scope, diffGeneration]);

  useEffect(
    () => () => {
      ctxControllerRef.current?.dispose();
    },
    [],
  );

  const toggleCollapse = useCallback(
    (fileId: string) => {
      const file = files.find((f) => f.id === fileId);
      const defaultCollapsed = file ? shouldAutoCollapseFile(file) : false;
      setCollapsedOverrides((prev) => {
        const cur = prev[fileId] ?? defaultCollapsed;
        return { ...prev, [fileId]: !cur };
      });
    },
    [files],
  );

  const handleExpandContext = useCallback(
    (
      filePath: string,
      section: DiffFile["section"],
      gapKey: string,
      gap: HunkGap,
    ) => {
      const loader: ContextLoaderFn =
        fetchContext ??
        ((p, o) => api.threadDiffContext(threadId, p, o));
      void ctxControllerRef.current?.expand(filePath, section, gapKey, gap, loader);
    },
    [fetchContext, threadId],
  );

  const handleKeyDown = useCallback(
    (ev: React.KeyboardEvent<HTMLDivElement>) => {
      const dir = shouldHandleDiffNavKey({
        key: ev.key,
        ctrlKey: ev.ctrlKey,
        metaKey: ev.metaKey,
        altKey: ev.altKey,
        target: ev.target as { tagName?: string; isContentEditable?: boolean } | null,
      });
      if (!dir || files.length === 0) return;
      ev.preventDefault();
      setActiveIdx((cur) => {
        const next = nextFileIndex(cur, dir, files.length);
        const targetFile = files[next];
        if (targetFile) {
          const el = cardRefs.current.get(targetFile.id);
          el?.scrollIntoView?.({ block: "nearest" });
        }
        return next;
      });
    },
    [files],
  );

  const groups = useMemo(
    () => groupDiffFilesForSurface(files, scope),
    [files, scope],
  );

  const renderCard = ({ file, index }: { file: DiffFile; index: number }) => {
    const autoCollapsed = shouldAutoCollapseFile(file);
    const collapsed = collapsedOverrides[file.id] ?? autoCollapsed;
    return (
      <DiffFileCard
        key={file.id}
        file={file}
        scope={scope}
        viewMode={viewMode}
        collapsed={collapsed}
        autoCollapsed={autoCollapsed && collapsedOverrides[file.id] === undefined}
        active={index === activeIdx}
        onToggleCollapse={toggleCollapse}
        onAsk={onAsk}
        onExpandContext={handleExpandContext}
        expandedGaps={activeExpandedGaps}
        cardRef={(el) => {
          if (el) cardRefs.current.set(file.id, el);
          else cardRefs.current.delete(file.id);
        }}
      />
    );
  };

  return (
    <div
      className={"dv-root" + (wrapLines ? " dv-wrap" : "")}
      data-diff-viewer
      data-diff-view-mode={viewMode}
      data-diff-wrap={wrapLines ? "true" : "false"}
      tabIndex={-1}
      onKeyDown={handleKeyDown}
    >
      {truncated && (
        <div className="dv-banner-warn" data-diff-response-truncated>
          Large worktree diff capped for speed — some files or lines are truncated.
        </div>
      )}
      {groups.map((group, gIdx) =>
        group.attr ? (
          <div
            key={`${group.attr}-${gIdx}`}
            className="dv-group"
            {...{ [`data-diff-${group.attr}`]: true }}
          >
            {group.entries.map(renderCard)}
          </div>
        ) : (
          <div key={`tracked-${gIdx}`} className="dv-group">
            {group.entries.map(renderCard)}
          </div>
        ),
      )}
    </div>
  );
});
