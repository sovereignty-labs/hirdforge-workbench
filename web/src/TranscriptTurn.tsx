// Opus P1-10b Part 1: the durable transcript turn renderer, extracted from
// App.tsx. `TurnBlock` renders one turn top-down chronologically — the user
// prompt that triggered it, then thinking, plan, and tools (what happened
// before any answer), then the assistant reply rows with any mid-turn steers
// interleaved, then the turn's calm hover/focus meta row. DOM structure,
// class names, `data-*` attributes and `[title=...]` selectors are preserved
// exactly as they were in App.tsx; `ToolFold`/`PlanList`/`ThoughtFold` live
// in ./ToolLines (the running live card shares them).
import {
  memo,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import type {
  HarnessInfo,
  MessageView,
  TurnView,
  VisualArtifact,
} from "./api";
import { api, isAbortError } from "./api";
import { harnessName } from "./appShared";
import { partitionTurnMessages, type ChronoMessageRow } from "./composerUx";
import { relativeAge } from "./heldShared";
import { pairToolLines } from "./toolPairing";
import { artifactHtmlCache } from "./threadCache";
import { effectiveTheme } from "./theme";
import {
  ChevronIcon,
  CopyButton,
  formatDuration,
  PaperclipIcon,
} from "./ui";
import { PlanList, ThoughtFold, ToolFold, WakeFold } from "./ToolLines";
import { shouldShowTurnReceipt, TurnReceipt } from "./TurnReceipt";
import { AssistantReplyText } from "./assistantClamp";
import { detectWake } from "./wakeFold";

// P15 (D45): sandboxed inline visual artifact renderer.
// Fetches HTML through the authenticated API and mounts it in
// <iframe sandbox="allow-scripts" srcDoc={html}> (opaque null origin — no
// allow-same-origin, no cookies/tokens), syncing theme changes live via
// postMessage({ type: "workbench:theme", theme }).
export function VisualArtifactList({
  artifacts,
  onDelete,
}: {
  artifacts: VisualArtifact[];
  onDelete: (artifactId: string) => void;
}) {
  if (artifacts.length === 0) {
    return null;
  }
  return (
    <div className="artifact-list" data-visual-artifacts>
      {artifacts.map((art) => (
        <VisualArtifactCard key={art.id} artifact={art} onDelete={onDelete} />
      ))}
    </div>
  );
}

function VisualArtifactCard({
  artifact,
  onDelete,
}: {
  artifact: VisualArtifact;
  onDelete: (artifactId: string) => void;
}) {
  const [html, setHtml] = useState<string | null>(
    () => artifactHtmlCache.get(artifact.id) ?? null,
  );
  const [err, setErr] = useState<string | null>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const iframeRef = useRef<HTMLIFrameElement | null>(null);

  useEffect(() => {
    const cached = artifactHtmlCache.get(artifact.id);
    setErr(null);
    if (cached !== undefined) {
      setHtml(cached);
      return;
    }
    setHtml(null);
    const ac = new AbortController();
    api
      .getArtifactHtml(artifact.thread_id, artifact.id, { signal: ac.signal })
      .then((doc) => {
        if (ac.signal.aborted) return;
        artifactHtmlCache.set(artifact.id, doc);
        setHtml(doc);
      })
      .catch((e) => {
        if (!ac.signal.aborted && !isAbortError(e)) {
          setErr(e instanceof Error ? e.message : String(e));
        }
      });
    return () => {
      ac.abort();
    };
  }, [artifact.thread_id, artifact.id]);

  const syncTheme = useCallback(() => {
    const win = iframeRef.current?.contentWindow;
    if (!win) return;
    win.postMessage({ type: "workbench:theme", theme: effectiveTheme() }, "*");
  }, []);

  useEffect(() => {
    const obs = new MutationObserver(() => syncTheme());
    obs.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ["data-theme"],
    });
    const mq =
      typeof window.matchMedia === "function"
        ? window.matchMedia("(prefers-color-scheme: dark)")
        : null;
    const onMq = () => syncTheme();
    mq?.addEventListener?.("change", onMq);
    return () => {
      obs.disconnect();
      mq?.removeEventListener?.("change", onMq);
    };
  }, [syncTheme]);

  const onDownload = () => {
    if (html === null) return;
    const blob = new Blob([html], { type: "text/html;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    const safeName =
      artifact.title.replace(/[^a-zA-Z0-9._-]+/g, "-").replace(/^-|-$/g, "") ||
      artifact.id;
    a.href = url;
    a.download = `${safeName}.html`;
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  };

  return (
    <div className="artifact-card" data-visual-artifact={artifact.id}>
      <div className="artifact-bar">
        <span className="artifact-title" title={artifact.title}>
          {artifact.title}
        </span>
        <span className="artifact-actions">
          {html !== null && (
            <button
              type="button"
              className="artifact-action"
              onClick={onDownload}
              title="Download standalone HTML"
            >
              Download
            </button>
          )}
          {confirmDelete ? (
            <>
              <button
                type="button"
                className="artifact-action artifact-action-danger"
                data-artifact-delete-confirm={artifact.id}
                onClick={() => onDelete(artifact.id)}
              >
                Delete
              </button>
              <button
                type="button"
                className="artifact-action"
                onClick={() => setConfirmDelete(false)}
              >
                Cancel
              </button>
            </>
          ) : (
            <button
              type="button"
              className="artifact-action"
              data-artifact-delete={artifact.id}
              onClick={() => setConfirmDelete(true)}
              title="Remove visual artifact"
            >
              Remove
            </button>
          )}
        </span>
      </div>
      {err !== null ? (
        <div className="artifact-error">
          Failed to load visual artifact: {err}
        </div>
      ) : html === null ? (
        <div className="meta">loading visual…</div>
      ) : (
        <iframe
          ref={iframeRef}
          className="artifact-frame"
          sandbox="allow-scripts"
          srcDoc={html}
          title={artifact.title}
          style={{ height: `${artifact.height}px` }}
          onLoad={syncTheme}
        />
      )}
    </div>
  );
}


// --- the user rows of a turn ---------------------------------------------------

/**
 * Steer-dedupe mask for one turn's chronological rows.
 *
 * While a turn is RUNNING, the live card (LiveTranscript) renders every
 * steer line live, AND the backend persists the steered message into the
 * durable transcript with the same turn_id (cmd/workbench-server/messages.go
 * trims the line once, then both records and emits it verbatim). Without a
 * mask, every steer appears twice in the stream and collapses to one when
 * the turn retires.
 *
 * The returned boolean array is aligned with `rows`: `true` means "suppress
 * this row in TurnBlock because LiveTranscript is rendering it right below".
 * Matching is a multiset (count map) on trimmed text, so two identical
 * steered lines with only one live steer line only suppress one row.
 *
 * Safety: when the turn is NOT running, or no live steer lines are present
 * (e.g. after a mid-turn browser reload), the mask is all-false — every
 * user row renders normally, so zero messages are ever lost.
 */
export function liveDuplicatedUserRowMask(
  state: TurnView["state"],
  rows: readonly ChronoMessageRow[],
  liveSteerLines?: readonly string[],
): boolean[] {
  const mask = new Array<boolean>(rows.length).fill(false);
  if (state !== "running" || !liveSteerLines || liveSteerLines.length === 0) {
    return mask;
  }
  const counts = new Map<string, number>();
  for (const line of liveSteerLines) {
    const key = line.trim();
    if (key === "") continue;
    counts.set(key, (counts.get(key) ?? 0) + 1);
  }
  const firstUserIndex = rows.findIndex((r) => r.kind === "user");
  for (let idx = 0; idx < rows.length; idx++) {
    if (idx === firstUserIndex) continue; // the triggering prompt is never a steer
    const row = rows[idx];
    if (row.kind !== "user") continue;
    const text = (row.message.text ?? "").trim();
    const n = counts.get(text) ?? 0;
    if (n > 0) {
      counts.set(text, n - 1);
      mask[idx] = true;
    }
  }
  return mask;
}

const USER_MSG_COLLAPSE_CHARS = 600;
const USER_MSG_COLLAPSE_LINES = 8;

const UserMessageText = memo(function UserMessageText({
  text,
}: {
  text: string;
}) {
  const lineCount = useMemo(() => text.split("\n").length, [text]);
  const collapsible =
    text.length > USER_MSG_COLLAPSE_CHARS ||
    lineCount > USER_MSG_COLLAPSE_LINES;
  const [expanded, setExpanded] = useState(false);

  if (!collapsible) {
    return <div className="msg-text">{text}</div>;
  }

  const collapsed = !expanded;
  return (
    <div
      className="msg-text-wrap"
      data-user-msg-collapsed={collapsed ? "true" : "false"}
    >
      <div
        className={"msg-text" + (collapsed ? " msg-text-collapsed" : "")}
        onClick={() => {
          if (!collapsed) return;
          if (window.getSelection()?.toString()) return;
          setExpanded(true);
        }}
      >
        {text}
      </div>
      <button
        type="button"
        className="msg-user-toggle"
        data-user-msg-toggle
        aria-expanded={expanded}
        onClick={() => setExpanded((v) => !v)}
      >
        <span className={"fold-chev" + (expanded ? " open" : "")} aria-hidden>
          <ChevronIcon />
        </span>
        <span>
          {expanded
            ? "Collapse message"
            : `Show full message (${lineCount.toLocaleString()} lines · ${text.length.toLocaleString()} chars)`}
        </span>
      </button>
    </div>
  );
});

export const TurnUserRow = memo(function TurnUserRow({
  row,
  steered,
}: {
  row: ChronoMessageRow;
  steered: boolean;
}) {
  const m = row.message as MessageView;
  // Automated wakes (subagent completion, PR monitor, scheduled round/loop)
  // render as a quiet 1-line collapsed WakeFold row — never as a giant user
  // bubble flooding the transcript. Telemetry data attrs are preserved.
  const wake = detectWake(m.text, m.origin);
  if (wake !== null) {
    return (
      <div
        data-msg={m.id}
        data-msg-role="wake"
        data-wake-kind={wake.kind}
        data-turn-steer={steered ? "true" : undefined}
        data-msg-steered={steered ? "true" : undefined}
      >
        <WakeFold text={m.text} origin={m.origin} />
      </div>
    );
  }
  return (
    <div
      className="msg msg-user"
      data-msg={m.id}
      data-msg-role="user"
      data-turn-steer={steered ? "true" : undefined}
      data-msg-steered={steered ? "true" : undefined}
    >
      {m.text !== "" && <UserMessageText text={m.text} />}
      {(m.attachments ?? []).length > 0 && (
        <div className="attachments">
          {(m.attachments ?? []).map((a) => (
            <span
              className="chip mono attachment-chip"
              key={a.id}
              data-attachment-chip={a.id}
              title={a.path}
            >
              <PaperclipIcon />
              {a.name}
            </span>
          ))}
        </div>
      )}
    </div>
  );
});

// --- the durable turn -----------------------------------------------------------

export const TurnBlock = memo(function TurnBlock({
  threadId,
  turn,
  messages,
  artifacts,
  harnesses,
  isLatestTurn = false,
  liveSteerLines,
  currentWorktreeHead = null,
  reviewDrawerOpen = false,
  onReviewChanges,
  onDeleteArtifact,
}: {
  threadId: string | null;
  turn: TurnView;
  messages: MessageView[];
  artifacts: VisualArtifact[];
  harnesses: HarnessInfo[] | null;
  // Wave 2A: the latest turn's assistant reply never clamps, and its tool
  // calls stay expanded; older turns start with tools folded to 1 line and
  // long replies auto-clamped.
  isLatestTurn?: boolean;
  // Steer dedupe: while this turn is running, LiveTranscript renders the
  // steer lines live; the persisted user rows for those steers are
  // suppressed here so they never double-echo. Pass the thread's live steer
  // lines ONLY for the running turn; empty/omitted means "render everything"
  // (finished turns, mid-turn reloads).
  liveSteerLines?: readonly string[];
  currentWorktreeHead?: string | null;
  reviewDrawerOpen?: boolean;
  onReviewChanges?: (filePath?: string) => void;
  onDeleteArtifact: (artifactId: string) => void;
}) {
  const tools = useMemo(() => pairToolLines(turn), [turn]);
  const [focusToolCall, setFocusToolCall] = useState<{
    callId: string;
    nonce: number;
  } | null>(null);
  const focusNonceRef = useRef(0);
  const handleInspectToolCall = useCallback((callId: string) => {
    focusNonceRef.current += 1;
    setFocusToolCall({ callId, nonce: focusNonceRef.current });
  }, []);
  const wallMs =
    turn.finished_at !== null
      ? Date.parse(turn.finished_at) - Date.parse(turn.started_at)
      : NaN;
  const showReceipt =
    turn.state !== "running" && shouldShowTurnReceipt(turn.receipt);
  const assistant = messages.filter((m) => m.role === "assistant");
  const reply = assistant.map((m) => m.text).join("\n\n");
  const isOptimistic = turn.id.startsWith("opt_turn_");
  // Stage F: persisted turns with a mid-turn steer render in chronological
  // message order (assistant pre-steer -> user steer -> assistant
  // post-steer) instead of grouping all user messages above all assistant
  // messages.
  const rows = useMemo(
    () =>
      partitionTurnMessages(messages).map(
        (r) => ({ kind: r.kind, message: r.message }) as ChronoMessageRow,
      ),
    [messages],
  );
  // Steer dedupe: rows the live card is already rendering (running turn
  // only) are suppressed here — see liveDuplicatedUserRowMask.
  const suppressRow = useMemo(
    () => liveDuplicatedUserRowMask(turn.state, rows, liveSteerLines),
    [turn.state, rows, liveSteerLines],
  );
  return (
    <div
      className={
        "turn turn-" + turn.state + (isOptimistic ? " turn-optimistic" : "")
      }
      data-turn={turn.id}
      data-turn-optimistic={isOptimistic ? "true" : undefined}
    >
      {isOptimistic && (
        <div className="turn-sending-note" data-turn-sending>
          <span className="dot dot-live" aria-hidden />
          sending…
        </div>
      )}
      {/* P0-1: the turn reads top-down chronologically — the user prompt
          that triggered it, then thinking, plan, and tools (what happened
          before any answer), then the assistant reply rows with any
          mid-turn steers interleaved, then the turn's meta row. The running
          turn's tool lines stream in the live card; the durable list shows
          them the moment the turn retires. */}
      {(() => {
        // Hoist only the SINGLE first user prompt (above thought/plan/tools);
        // any further user rows render chronologically below so a multi-prompt
        // turn never silently drops a row.
        const firstUserIndex = rows.findIndex((r) => r.kind === "user");
        if (firstUserIndex < 0) return null;
        return <TurnUserRow row={rows[firstUserIndex]} steered={false} />;
      })()}
      {turn.state !== "running" && <ThoughtFold text={turn.thought ?? ""} />}
      {turn.state !== "running" && <PlanList entries={turn.plan ?? []} />}
      {turn.state !== "running" && (
        <ToolFold
          tools={tools}
          defaultCollapsed
          focusToolCall={focusToolCall}
          turnState={turn.state}
          checksStatus={turn.receipt?.checks?.status}
        />
      )}
      <VisualArtifactList artifacts={artifacts} onDelete={onDeleteArtifact} />
      {/* Chronological message rows: assistant output with mid-turn steer
          user rows interleaved in real order (Stage F). The first user
          prompt already rendered above (thought/plan/tools), so the rows
          below carry every assistant message and every steered user row. */}
      {rows.map((row, idx) => {
        if (row.kind === "user") {
          const m = row.message as MessageView;
          if (idx === rows.findIndex((r) => r.kind === "user")) {
            return null; // rendered as the turn's hoisted first prompt above
          }
          if (suppressRow[idx]) {
            // LiveTranscript renders this steer live right below the
            // durable card while the turn is running — skip it here.
            return null;
          }
          const steered =
            rows.findIndex((r) => r.kind === "assistant") >= 0 &&
            idx > rows.findIndex((r) => r.kind === "assistant");
          return <TurnUserRow key={m.id} row={row} steered={steered} />;
        }
        const m = row.message as MessageView;
        return (
          <div
            className="msg msg-assistant"
            key={m.id}
            data-msg={m.id}
            data-msg-role="assistant"
          >
            <AssistantReplyText
              text={m.text}
              isLatestTurn={isLatestTurn && turn.state !== "running"}
              className="md"
            />
          </div>
        );
      })}
      {turn.state === "error" &&
        turn.auth_expired &&
        turn.harness_id &&
        turn.harness_id !== "native" && (
          <div
            className="turn-auth-banner"
            data-turn-auth-expired={turn.harness_id}
          >
            <div className="turn-auth-banner-text">
              <strong>Auth expired</strong> —{" "}
              {harnessName(turn.harness_id, harnesses)} credentials need to be
              refreshed.
            </div>
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => {
                const params = new URLSearchParams({
                  reauth: turn.harness_id!,
                });
                if (threadId) params.set("thread", threadId);
                window.location.hash = `#settings/harnesses?${params.toString()}`;
              }}
              data-turn-reauth-link={turn.harness_id}
            >
              Re-auth in Settings → Harnesses
            </button>
          </div>
        )}
      {turn.state === "error" && turn.error && (
        <div className="turn-error-box mono" data-turn-error>
          {turn.error}
        </div>
      )}
      {showReceipt && turn.receipt && (
        <TurnReceipt
          receipt={turn.receipt}
          currentWorktreeHead={currentWorktreeHead}
          reviewDrawerOpen={reviewDrawerOpen}
          onReviewChanges={onReviewChanges}
          onInspectToolCall={handleInspectToolCall}
        />
      )}
      {/* The turn's record, under the reply: state in form (the dot), then
          what ran it and what it cost. A running turn has no footer — the
          live card below carries its state. */}
      {turn.state !== "running" && (
        <div className="view-sub turn-meta">
          {turn.state === "finished" ? (
            <span className="turn-state" data-turn-state="finished">
              <span className="dot dot-ok" aria-hidden />
              done
            </span>
          ) : turn.state === "error" ? (
            <span className="turn-state turn-state-err" data-turn-state="error">
              <span className="dot dot-err" aria-hidden />
              failed
            </span>
          ) : (
            <span
              className="turn-state turn-state-stopped"
              data-turn-state="stopped"
            >
              <span className="dot dot-stopped" aria-hidden />
              stopped
            </span>
          )}
          {turn.harness_id && turn.harness_id !== "native" && (
            <span className="meta-item" data-turn-harness title="harness">
              {harnessName(turn.harness_id, harnesses)}
              {turn.harness_version ? ` ${turn.harness_version}` : ""}
            </span>
          )}
          {!(showReceipt && Boolean(turn.receipt?.model?.trim())) && (
            <span className="meta-item mono" title="model">
              {turn.model}
            </span>
          )}
          {turn.effort !== null && (
            <span className="meta-item" title="reasoning effort">
              effort: {turn.effort}
            </span>
          )}
          {/* The default access mode is noise; show it only when non-default. */}
          {turn.access_mode !== "standard" && (
            <span className="meta-item" title="access mode">
              {turn.access_mode}
            </span>
          )}
          {turn.stop_reason && turn.stop_reason !== "end_turn" && (
            <span
              className="meta-item"
              data-stop-reason
              title="why the harness stopped"
            >
              {turn.stop_reason}
            </span>
          )}
          {(turn.stop_reason === "max_turns_reached" ||
            (turn.max_tool_rounds ?? 0) > 0) && (
            <span
              className="meta-item badge-max-turns"
              data-max-turns
              title={
                turn.stop_reason === "max_turns_reached"
                  ? `the tool loop hit this turn's per-turn round cap (${turn.max_tool_rounds})`
                  : "the tool loop's per-turn round cap that applied to this turn"
              }
            >
              MaxTurns {turn.max_tool_rounds}
              {turn.stop_reason === "max_turns_reached"
                ? `/${turn.max_tool_rounds}`
                : ""}
            </span>
          )}
          {!showReceipt && Number.isFinite(wallMs) && wallMs >= 1000 && (
            <span className="meta-item" title="turn wall time">
              {formatDuration(wallMs)}
            </span>
          )}
          <span
            className="meta-item"
            title={new Date(
              turn.finished_at ?? turn.started_at,
            ).toLocaleString()}
          >
            {relativeAge(turn.finished_at ?? turn.started_at) === "now"
              ? "just now"
              : `${relativeAge(turn.finished_at ?? turn.started_at)} ago`}
          </span>
          {reply !== "" && (
            <CopyButton text={reply} label="copy reply" className="turn-copy" />
          )}
        </div>
      )}
    </div>
  );
});