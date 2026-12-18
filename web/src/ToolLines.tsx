import { memo, useEffect, useRef, useState } from "react";
import type { MessageOrigin, PlanEntry } from "./api";
import { formatAutoReview } from "./autoReview";
import { toolFoldAfter, toolTarget } from "./heldShared";
import { openOpsConsole } from "./hostExecElevated";
import type { HostExecElevatedState, ToolLine } from "./liveState";
import { Markdown } from "./markdown";
import { ChevronIcon, formatDuration } from "./ui";
import { detectWake } from "./wakeFold";

export function HostExecElevatedStatusView({
  elevated,
}: {
  elevated: HostExecElevatedState;
}) {
  if (elevated.status === "awaiting_confirmation") {
    const runAs = elevated.run_as === "root" ? "root" : elevated.run_as ? "kit" : null;
    return (
      <div
        className="tool-elevated tool-elevated-awaiting"
        data-host-elevated-status="awaiting_confirmation"
      >
        <span className="dot dot-wait" aria-hidden />
        <span className="tool-elevated-text" data-host-elevated-awaiting>
          awaiting security-key confirmation ·{" "}
          <span className="mono">{elevated.short ?? ""}</span>
        </span>
        {runAs !== null && (
          <span
            className={
              "pill pill-host-elevated" +
              (runAs === "root" ? " pill-host-elevated-root" : "")
            }
          >
            {runAs}
          </span>
        )}
        <span className="grow" />
        {elevated.confirm_url && (
          <button
            type="button"
            className="btn btn-primary tool-elevated-open"
            data-host-elevated-open
            title={elevated.expires_at ? `expires ${elevated.expires_at}` : undefined}
            onClick={() => openOpsConsole(elevated.confirm_url!)}
          >
            open ops console ↗
          </button>
        )}
      </div>
    );
  }

  if (elevated.status === "completed") {
    return (
      <div
        className="tool-elevated tool-elevated-completed"
        data-host-elevated-status="completed"
      >
        <span className="chip chip-ev mono">
          elevated
          {elevated.run_as ? ` · ${elevated.run_as}` : ""}
          {elevated.audit_seq !== undefined ? ` · audit #${elevated.audit_seq}` : ""}
        </span>
        {elevated.exit_code !== undefined && (
          <span className="meta-item mono">exit {elevated.exit_code}</span>
        )}
      </div>
    );
  }

  if (elevated.status === "rejected") {
    return (
      <div
        className="tool-elevated tool-elevated-warn"
        data-host-elevated-status="rejected"
      >
        <span className="chip chip-denied mono">
          elevated · rejected on ops console
          {elevated.run_as ? ` · ${elevated.run_as}` : ""}
        </span>
        {elevated.reason && <span className="meta">{elevated.reason}</span>}
      </div>
    );
  }

  if (elevated.status === "expired") {
    return (
      <div
        className="tool-elevated tool-elevated-warn"
        data-host-elevated-status="expired"
      >
        <span className="chip chip-denied mono">
          elevated · confirmation expired
          {elevated.run_as ? ` · ${elevated.run_as}` : ""}
        </span>
      </div>
    );
  }

  if (elevated.status === "cancelled") {
    return (
      <div
        className="tool-elevated tool-elevated-warn"
        data-host-elevated-status="cancelled"
      >
        <span className="chip mono">
          elevated · confirmation cancelled
          {elevated.run_as ? ` · ${elevated.run_as}` : ""}
        </span>
      </div>
    );
  }

  if (elevated.status === "refused" || elevated.status === "failed") {
    return (
      <div
        className="tool-elevated tool-elevated-err"
        data-host-elevated-status={elevated.status}
      >
        <span className="chip chip-denied mono">
          {elevated.status === "refused"
            ? "elevated · refused by opsd"
            : "elevated · execution failed"}
          {elevated.run_as ? ` · ${elevated.run_as}` : ""}
        </span>
        {(elevated.error ?? elevated.reason) && (
          <span className="meta">{elevated.error ?? elevated.reason}</span>
        )}
      </div>
    );
  }

  return (
    <div
      className="tool-elevated tool-elevated-err"
      data-host-elevated-status="unavailable"
    >
      <span className="chip chip-denied mono">
        elevated · opsd unavailable
        {elevated.run_as ? ` · ${elevated.run_as}` : ""}
      </span>
      {(elevated.error ?? elevated.reason) && (
        <span className="meta">{elevated.error ?? elevated.reason}</span>
      )}
    </div>
  );
}

// The shared tool-line row (live tail and durable turns render through it):
// state in form — dot (live/ok/err), args, decision linkage, denial, the
// evidence chip on completion. Phase 8 law: dots carry the temperature, the
// chips stay cool phosphor for machine evidence, denials read crit.
// Wave 2C: memoized — streaming text deltas re-render the fold, but a
// completed tool line whose props are unchanged skips the render entirely.
export const ToolLineRow = memo(function ToolLineRow({
  t,
  highlighted = false,
  forceOpenNonce = 0,
}: {
  t: ToolLine;
  highlighted?: boolean;
  forceOpenNonce?: number;
}) {
  const [open, setOpen] = useState(false);
  const rowRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (forceOpenNonce > 0) {
      setOpen(true);
      rowRef.current?.scrollIntoView?.({ behavior: "smooth", block: "nearest" });
    }
  }, [forceOpenNonce]);
  // Once the call has ended, its evidence (the command that ran, the path it
  // touched) is the ground truth for the target; before that, the args.
  const evidenceTarget =
    t.end !== undefined
      ? (t.end.evidence.command ?? t.end.evidence.path)
      : undefined;
  const target = evidenceTarget ?? toolTarget(t.args_excerpt);
  // B7: prefer the fuller failure diagnostic excerpt (which preserves trailing
  // test failure lines) when present, falling back to evidence.summary.
  const summaryText =
    t.end?.result_excerpt && t.end.result_excerpt.trim() !== ""
      ? t.end.result_excerpt
      : (t.end?.evidence.summary ?? "");
  const expandable =
    (t.args_excerpt !== "" && t.args_excerpt !== target) ||
    summaryText !== "";
  const state =
    t.denied !== undefined
      ? "denied"
      : t.end === undefined
        ? "running"
        : t.end.ok
          ? "ok"
          : "err";
  // Auto-review metadata (Wave 2B): the start frame's takes priority, the
  // end frame's fills in; null renders nothing.
  const autoReview = formatAutoReview(t.auto_review ?? t.end?.auto_review);
  return (
    <div
      ref={rowRef}
      className={
        "tool-line" +
        (open ? " open" : "") +
        (highlighted ? " tool-highlighted" : "") +
        ` tool-${state}`
      }
      data-tool-line={t.call_id}
      data-tool-highlighted={highlighted ? "true" : undefined}
      {...(t.denied !== undefined ? { "data-tool-denied": t.denied } : {})}
    >
      <div className="tool-head">
        {state === "denied" || state === "err" ? (
          <span className="dot dot-err" aria-hidden />
        ) : state === "running" ? (
          <span
            className={
              "dot " +
              (t.elevated?.status === "awaiting_confirmation" ? "dot-wait" : "dot-live")
            }
            aria-hidden
          />
        ) : (
          <span className="dot dot-ok" aria-hidden />
        )}
        <span className="tool-name">{t.tool}</span>
        {target !== "" && (
          <span
            className="tool-target mono"
            title={evidenceTarget !== undefined ? t.end?.evidence.summary : target}
            {...(evidenceTarget !== undefined ? { "data-evidence-detail": "" } : {})}
          >
            {target}
          </span>
        )}
        <span className="grow" />
        {(t.unrouted === true || t.end?.unrouted === true) && (
          <span
            className="chip chip-denied"
            data-unrouted-chip
            title="this harness did this without asking or routing it"
          >
            unrouted
          </span>
        )}
        {autoReview !== null && (
          <span
            className="chip chip-auto-review mono"
            data-tool-auto-review
            title={autoReview.detail ?? autoReview.badge}
          >
            {autoReview.badge}
          </span>
        )}
        {t.decision_id !== undefined && (
          <span className="chip mono" data-tool-decision title="the approval this call ran under">
            approved · {t.decision_id}
          </span>
        )}
        {t.denied !== undefined && (
          <span className="chip chip-denied" data-denied-chip>
            denied · {t.denied}
          </span>
        )}
        {t.end !== undefined && (
          <span className="chip chip-ev" data-evidence-chip>
            <span className="sr-only">{t.tool} </span>
            {t.end.ok ? "ok" : "err"} · {formatDuration(t.end.duration_ms)}
          </span>
        )}
        {expandable && (
          <button
            type="button"
            className="tool-more"
            data-tool-more
            aria-expanded={open}
            aria-label={open ? "hide arguments" : "show arguments"}
            title={open ? "hide arguments" : "show arguments"}
            onClick={() => setOpen((v) => !v)}
          >
            <ChevronIcon />
          </button>
        )}
      </div>
      {t.elevated !== undefined && <HostExecElevatedStatusView elevated={t.elevated} />}
      {open && (
        <>
          {t.args_excerpt !== "" && (
            <pre className="tool-args mono" data-tool-args>
              {prettyArgs(t.args_excerpt)}
            </pre>
          )}
          {summaryText !== "" && (
            <pre className="tool-args tool-output mono" data-tool-output>
              {summaryText}
            </pre>
          )}
        </>
      )}
    </div>
  );
});

function prettyArgs(excerpt: string): string {
  try {
    return JSON.stringify(JSON.parse(excerpt), null, 2);
  } catch {
    return excerpt;
  }
}

function toolPreview(tools: ToolLine[]): string {
  const names: string[] = [];
  for (const t of tools) {
    const name = t.tool.trim();
    if (name !== "" && names.indexOf(name) === -1) {
      names.push(name);
    }
  }
  const head = names.slice(0, 4);
  const rest = names.length - head.length;
  if (head.length === 0) {
    return "";
  }
  return rest > 0 ? `${head.join(" · ")} +${rest}` : head.join(" · ");
}

export function PlanList({ entries }: { entries: PlanEntry[] }) {
  if (entries.length === 0) return null;
  return (
    <ol className="plan-list" data-plan>
      {entries.map((e, i) => (
        <li key={`${i}-${e.content}`} data-plan-status={e.status || "pending"}>
          <span className="plan-mark" aria-hidden>
            {e.status === "completed" ? "✓" : e.status === "in_progress" ? "●" : "○"}
          </span>
          <span>{e.content}</span>
        </li>
      ))}
    </ol>
  );
}

// Wave 2C: memoized — a streaming delta elsewhere in the transcript must not
// re-render a thought fold whose text is unchanged.
export const ThoughtFold = memo(function ThoughtFold({ text }: { text: string }) {
  const [open, setOpen] = useState(false);
  if (text.trim() === "") return null;
  return (
    <div className="tool-fold" data-thought-fold={open ? "open" : "closed"}>
      <button
        type="button"
        className="tool-fold-btn"
        data-thought-toggle
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
      >
        <span className={"fold-chev" + (open ? " open" : "")} aria-hidden>
          <ChevronIcon />
        </span>
        <span>thinking</span>
      </button>
      {open && (
        <div className="thought-body md" data-thought-text>
          <Markdown text={text} />
        </div>
      )}
    </div>
  );
});

export interface ToolFailureSummary {
  kind: "none" | "failed" | "recovered";
  count: number;
  failedCount: number;
  recoveredCount: number;
  label: string;
  failedLabel: string;
  recoveredLabel: string;
  tooltip: string;
  recoveredTooltip: string;
}

const RETRY_TARGET_KEYS = [
  "command",
  "path",
  "file_path",
  "pattern",
  "url",
  "query",
  "description",
  "name",
] as const;

function rawArgsTarget(excerpt: string): string | null {
  if (excerpt === "" || !/\S/.test(excerpt)) return "";
  try {
    const parsed: unknown = JSON.parse(excerpt);
    if (parsed !== null && typeof parsed === "object" && !Array.isArray(parsed)) {
      const rec = parsed as Record<string, unknown>;
      for (const k of RETRY_TARGET_KEYS) {
        const v = rec[k];
        if (typeof v === "string" && v !== "") return v;
      }
      return "";
    }
  } catch {
    // Truncated/invalid JSON: inspect target keys in priority order. If a key
    // is present, only accept a complete unescaped closing-quote string literal
    // right after its colon; if its value is truncated/incomplete, immediately
    // return null instead of falling through to lower-priority keys.
    if (/^\s*\{/.test(excerpt)) {
      for (const k of RETRY_TARGET_KEYS) {
        const keyRe = new RegExp(`(?:[\\{,]\\s*)"${k}"\\s*:\\s*`);
        const keyMatch = keyRe.exec(excerpt);
        if (!keyMatch) continue;
        const valueSlice = excerpt.slice(keyMatch.index + keyMatch[0].length);
        const litMatch = /^("(?:[^"\\]|\\.)*")/.exec(valueSlice);
        if (!litMatch || !litMatch[1]) {
          return null;
        }
        try {
          const decoded: unknown = JSON.parse(litMatch[1]);
          if (typeof decoded === "string" && decoded !== "") {
            return decoded;
          }
        } catch {
          // Malformed escape sequence in matched literal -> treat as unrecoverable.
        }
        return null;
      }
      return null;
    }
  }
  return excerpt;
}

function toolRetryKey(t: ToolLine): { tool: string; target: string | null } {
  const tool = t.tool.trim().toLowerCase();
  const evidencePath = t.end?.evidence?.path;
  if (typeof evidencePath === "string" && evidencePath !== "") {
    return { tool, target: evidencePath };
  }
  const evidenceCmd = t.end?.evidence?.command;
  if (typeof evidenceCmd === "string" && evidenceCmd !== "") {
    return { tool, target: evidenceCmd };
  }
  return {
    tool,
    target: rawArgsTarget(t.args_excerpt),
  };
}

function matchesRetry(
  failedKey: { tool: string; target: string | null },
  okKey: { tool: string; target: string | null },
): boolean {
  if (failedKey.tool === "" || failedKey.tool !== okKey.tool) return false;
  if (failedKey.target === null || okKey.target === null) return false;
  if (failedKey.target !== "") {
    return okKey.target === failedKey.target;
  }
  return true;
}

/**
 * Classifies failed tool calls in a turn using concrete per-call retry evidence:
 * - A failed tool call `i` is only considered recovered/retried when the turn
 *   itself finished cleanly (`turnState === "finished"` and `checksStatus !==
 *   "failed"`), the call was not policy-denied, AND a later call `j > i` with
 *   the same tool name (and matching target path/command when present) succeeded.
 * - Any failed tool call without a matching later successful retry remains
 *   counted as unresolved `failed` (red), even if unrelated tools succeeded or
 *   checks passed.
 */
export function classifyToolFailures(
  tools: readonly ToolLine[],
  opts?: {
    turnState?: "running" | "finished" | "error" | "stopped";
    checksStatus?: "passed" | "failed" | "none";
  },
): ToolFailureSummary {
  const turnFinishedCleanly =
    opts?.turnState === "finished" && opts?.checksStatus !== "failed";

  const keys = tools.map((t) => toolRetryKey(t));
  let failedCount = 0;
  let recoveredCount = 0;
  const unresolvedNames: string[] = [];
  const recoveredNames: string[] = [];

  for (let i = 0; i < tools.length; i++) {
    const t = tools[i]!;
    const isDenied = t.denied !== undefined;
    const isErr = isDenied || (t.end !== undefined && !t.end.ok);
    if (!isErr) continue;

    let hasMatchingRetry = false;
    if (turnFinishedCleanly && !isDenied) {
      for (let j = i + 1; j < tools.length; j++) {
        const later = tools[j]!;
        if (later.denied === undefined && later.end !== undefined && later.end.ok) {
          if (matchesRetry(keys[i]!, keys[j]!)) {
            hasMatchingRetry = true;
            break;
          }
        }
      }
    }

    const name = t.tool.trim();
    if (hasMatchingRetry) {
      recoveredCount += 1;
      if (name !== "" && !recoveredNames.includes(name)) {
        recoveredNames.push(name);
      }
    } else {
      failedCount += 1;
      if (name !== "" && !unresolvedNames.includes(name)) {
        unresolvedNames.push(name);
      }
    }
  }

  const total = failedCount + recoveredCount;
  if (total === 0) {
    return {
      kind: "none",
      count: 0,
      failedCount: 0,
      recoveredCount: 0,
      label: "",
      failedLabel: "",
      recoveredLabel: "",
      tooltip: "",
      recoveredTooltip: "",
    };
  }

  const failedNamesSuffix =
    unresolvedNames.length > 0 ? ` (${unresolvedNames.join(", ")})` : "";
  const recoveredNamesSuffix =
    recoveredNames.length > 0 ? ` (${recoveredNames.join(", ")})` : "";

  const failedLabel = failedCount > 0 ? `${failedCount} failed` : "";
  const recoveredLabel = recoveredCount > 0 ? `${recoveredCount} retried` : "";
  const failedTooltip =
    failedCount > 0
      ? `${failedCount} failed tool ${failedCount === 1 ? "call" : "calls"}${failedNamesSuffix}`
      : "";
  const recoveredTooltip =
    recoveredCount > 0
      ? `Retried and succeeded on same tool${recoveredNamesSuffix} — expand to inspect`
      : "";

  if (failedCount === 0) {
    return {
      kind: "recovered",
      count: recoveredCount,
      failedCount: 0,
      recoveredCount,
      label: recoveredLabel,
      failedLabel: "",
      recoveredLabel,
      tooltip: recoveredTooltip,
      recoveredTooltip,
    };
  }

  const combinedLabel =
    recoveredCount > 0 ? `${failedLabel} · ${recoveredLabel}` : failedLabel;
  return {
    kind: "failed",
    count: failedCount,
    failedCount,
    recoveredCount,
    label: combinedLabel,
    failedLabel,
    recoveredLabel,
    tooltip: failedTooltip,
    recoveredTooltip,
  };
}

export const ToolFold = memo(function ToolFold({
  tools,
  pinLatest = false,
  defaultCollapsed = false,
  focusToolCall = null,
  turnState,
  checksStatus,
}: {
  tools: ToolLine[];
  pinLatest?: boolean;
  // Wave 2A: completed turns start collapsed to one crisp summary line —
  // the same ThoughtFold/WakeFold posture. Live running turns keep the
  // default (false) so their streaming lines stay visible.
  defaultCollapsed?: boolean;
  focusToolCall?: { callId: string; nonce: number } | null;
  turnState?: "running" | "finished" | "error" | "stopped";
  checksStatus?: "passed" | "failed" | "none";
}) {
  const turnKey = tools[0]?.call_id ?? "";
  const [choice, setChoice] = useState<{ id: string; open: boolean } | null>(
    null,
  );
  useEffect(() => {
    if (!focusToolCall) return;
    if (tools.some((t) => t.call_id === focusToolCall.callId)) {
      setChoice({ id: turnKey, open: true });
    }
  }, [focusToolCall, tools, turnKey]);
  if (tools.length === 0) {
    return null;
  }
  const many = tools.length > toolFoldAfter;
  const open =
    choice !== null && choice.id === turnKey
      ? choice.open
      : defaultCollapsed
        ? false
        : !many;
  const pinned = !open && pinLatest ? tools[tools.length - 1] : undefined;
  const shown = open ? tools : pinned !== undefined ? [pinned] : [];
  const hidden = tools.slice(0, tools.length - shown.length);
  const preview = toolPreview(hidden);
  const setOpen = (next: boolean): void => {
    setChoice({ id: turnKey, open: next });
  };
  const failureInfo = classifyToolFailures(tools, { turnState, checksStatus });
  const toolDurationMs = tools.reduce((s, t) => s + (t.end?.duration_ms ?? 0), 0);
  return (
    <div className="tool-fold" data-tool-fold={open ? "open" : "closed"}>
      {!open && hidden.length > 0 && (
        <button
          type="button"
          className="tool-fold-btn"
          data-tools-toggle
          aria-expanded={false}
          onClick={() => setOpen(true)}
        >
          <span className={"fold-chev" + (open ? " open" : "")} aria-hidden>
            <ChevronIcon />
          </span>
          <span
            data-tools-summary
            title={
              hidden.length === tools.length && defaultCollapsed
                ? "Sum of tool execution time"
                : undefined
            }
          >
            {hidden.length === tools.length
              ? defaultCollapsed
                ? `${tools.length} ${tools.length === 1 ? "tool" : "tools"} · ${formatDuration(
                    toolDurationMs,
                  )} in tools`
                : `${tools.length} tool calls`
              : `${hidden.length} earlier`}
          </span>
          {failureInfo.failedCount > 0 && (
            <span
              className="fold-failed"
              data-tools-failed
              title={failureInfo.tooltip}
            >
              {failureInfo.failedLabel}
            </span>
          )}
          {failureInfo.recoveredCount > 0 && (
            <span
              className="fold-recovered"
              data-tools-recovered
              title={failureInfo.recoveredTooltip}
            >
              {failureInfo.recoveredLabel}
            </span>
          )}
          {preview !== "" && <span className="meta">{preview}</span>}
        </button>
      )}
      {open && (hidden.length > 0 || many || defaultCollapsed) && (
        <button
          type="button"
          className="tool-fold-btn"
          data-tools-toggle
          aria-expanded={true}
          onClick={() => setOpen(false)}
        >
          <span className="fold-chev open" aria-hidden>
            <ChevronIcon />
          </span>
          <span>
            {hidden.length > 0 && !defaultCollapsed
              ? `${hidden.length} earlier`
              : `${tools.length} ${tools.length === 1 ? "tool" : "tools"}${
                  failureInfo.kind !== "none" ? ` (${failureInfo.label})` : ""
                }`}
          </span>
        </button>
      )}
      {shown.map((t) => {
        const isFocused =
          focusToolCall !== null && focusToolCall.callId === t.call_id;
        return (
          <ToolLineRow
            key={t.call_id}
            t={t}
            highlighted={isFocused}
            forceOpenNonce={isFocused ? focusToolCall.nonce : 0}
          />
        );
      })}
    </div>
  );
});

// WakeFold: automated wake prompts (subagent completion, PR monitor, and
// scheduled round/loop wakes) render as one quiet, default-collapsed row in
// the exact ThoughtFold/ToolFold aesthetic — never as a giant user bubble.
// Clicking the 1-line toggle expands the full wake payload underneath;
// clicking again collapses it. Non-wake text renders null (callers guard with
// detectWake / isWakeOrigin before reaching here in the common path, but the
// guard is cheap and keeps the component honest).

// WakeFoldRow: the hookless presentational row. `open` and `onToggle` are
// externalized so node-env tests can assert both states by calling this
// component directly (no DOM needed). WakeFoldOwn owns the collapsed state.
export const WakeFoldRow = memo(function WakeFoldRow({
  text,
  origin,
  open,
  onToggle,
}: {
  text: string;
  origin?: MessageOrigin | string;
  open: boolean;
  onToggle: () => void;
}) {
  const wake = detectWake(text, origin);
  if (wake === null) return null;
  return (
    <div
      className="tool-fold wake-fold"
      data-wake-fold={wake.kind}
      data-wake-kind={wake.kind}
      data-wake-open={open ? "open" : "closed"}
    >
      <button
        type="button"
        className="tool-fold-btn"
        data-wake-toggle
        aria-expanded={open}
        onClick={onToggle}
      >
        <span className={"fold-chev" + (open ? " open" : "")} aria-hidden>
          <ChevronIcon />
        </span>
        {wake.dotClass !== null && (
          <span className={"dot " + wake.dotClass} aria-hidden />
        )}
        <span className="wake-summary">{wake.summary}</span>
        {wake.statusLabel !== null && (
          <span className="wake-status meta">{wake.statusLabel}</span>
        )}
        {wake.excerpt !== null && !open && (
          <span className="meta">{wake.excerpt}</span>
        )}
      </button>
      {open && (
        <div className="thought-body wake-body md" data-wake-body>
          <Markdown text={text} />
        </div>
      )}
    </div>
  );
});

export const WakeFold = memo(function WakeFold({
  text,
  origin,
}: {
  text: string;
  origin?: MessageOrigin | string;
}) {
  const [open, setOpen] = useState(false);
  const wake = detectWake(text, origin);
  if (wake === null) return null;
  return (
    <WakeFoldRow
      text={text}
      origin={origin}
      open={open}
      onToggle={() => setOpen((v) => !v)}
    />
  );
});

// WakeFoldOrNull: render `text` as a WakeFold when it is an automated wake
// (by origin or deterministic prefix), otherwise null. Every transcript
// surface that might receive a wake routes user-role messages through here.
export const WakeFoldOrNull = memo(function WakeFoldOrNull({
  text,
  origin,
}: {
  text: string;
  origin?: MessageOrigin | string;
}) {
  const wake = detectWake(text, origin);
  if (wake === null) return null;
  return <WakeFold text={text} origin={origin} />;
});
