import { memo, useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { DragEvent, ReactNode } from "react";
import {
  type DecisionRecord,
  type MessagesResponse,
  type Thread,
  type TrustLease,
} from "./api";
import { pairToolLines } from "./toolPairing";
import { threadDisplayTitle } from "./appShared";
import { HeldCardView } from "./HeldCards";
import { TrustLeasePill } from "./TrustLeasePill";
import { useThreadLiveStatus, useThreadTranscript } from "./liveStore";
import { Markdown } from "./markdown";
import { PlanList, ThoughtFold, ToolFold } from "./ToolLines";
import { shouldShowTurnReceipt, TurnReceipt } from "./TurnReceipt";
import { AUTOTILE_DRAG_MIME } from "./autotileState";
import { StopIcon } from "./ui";
import "./autotileGrid.css";

/**
 * Drag payload key for thread drags across the Workbench shell. The rail
 * sets it on `dragstart`; the autotile dropzone reads it on `drop`, with
 * `text/plain` as the legacy fallback.
 */
export { AUTOTILE_DRAG_MIME };

/** Hard cap on simultaneously tiled threads (mirrors Lane 1's engine). */
const MAX_TILES_DEFAULT = 8;

/** Autotile grid density preset classes (matches autotileState.ts). */
export type AutotileGridClass =
  | "cols-1"
  | "cols-2"
  | "cols-4"
  | "cols-6"
  | "cols-8";

/**
 * Held-decision verdict body (POST /api/v1/threads/{id}/held/{did}/decision).
 * Defined locally so Wave 1B compiles 100% standalone, without importing the
 * state engine Lane 1 is building in parallel.
 */
export interface DecideBody {
  verdict: "approve" | "reject" | "modify";
  reason?: string;
  modified_args?: Record<string, unknown>;
  grant?: string;
}

/**
 * One keyboard chord the cockpit may claim: the shortcut key, the physical
 * code macOS produces for it (Alt+digit yields ¡™£¢…, Alt+Z yields Ω), and
 * whether the chord may fire while the caret sits in a text field. Digit
 * focus works anywhere in tiled mode; Alt+Z stays out of typing targets so
 * it never eats the composer's undo.
 */
export interface AutotileShortcut {
  key: string;
  code: string;
  allowTyping: boolean;
}

/**
 * Match a keydown against a registered shortcut chord: the physical code
 * decides when the browser reports one (macOS reports ¡™£¢ / Ω glyphs for
 * Alt chords), and `e.key` is the fallback for synthetic or code-less events.
 * A digit chord must never match a letter key event, so the fallback only
 * accepts the exact registered key character.
 */
export function matchAutotileShortcut(
  ev: { key: string; code?: string; altKey: boolean },
  sc: AutotileShortcut,
): boolean {
  if (!ev.altKey) return false;
  if (ev.code !== undefined && ev.code !== "") {
    return ev.code === sc.code;
  }
  return ev.key.toLowerCase() === sc.key.toLowerCase();
}

/**
 * The digit-focus and zoom chords Alt selects in the cockpit. Codes come
 * first: on macOS Alt+1..4 reports `¡™£¢` and Alt+Z reports `Ω`, so matching
 * `e.key` alone would silently fail — and worse, App's modeForAltKey would
 * then hijack the chord and switch workspaces out from under the grid.
 */
export const AUTOTILE_SHORTCUTS: readonly AutotileShortcut[] = [
  ...Array.from({ length: MAX_TILES_DEFAULT }, (_, i) => ({
    key: String(i + 1),
    code: `Digit${i + 1}`,
    allowTyping: true,
  })),
  { key: "z", code: "KeyZ", allowTyping: false },
];

/**
 * True when a keydown should be claimed by the grid instead of falling
 * through to App's workspace shortcuts: Alt+1..8 (tile focus, any surface)
 * or Alt+Z (zoom, never inside a text field), with `e.key` fallback for
 * layouts that report no physical code.
 */
export function autotileShortcutMatch(
  ev: { key: string; code?: string; altKey: boolean },
  target: EventTarget | null,
): boolean {
  if (!ev.altKey) return false;
  for (const sc of AUTOTILE_SHORTCUTS) {
    if (!matchAutotileShortcut(ev, sc)) continue;
    if (!sc.allowTyping && isTypingTarget(target)) return false;
    return true;
  }
  return false;
}

/**
 * Wrap the owner's decide callback so a rejection NEVER escapes into
 * HeldCardView: the card awaits it and relies on the boolean verdict to
 * clear its busy state, so an unhandled throw would freeze the card and
 * leak a rejected promise. Failures resolve to `false` (card re-enables).
 */
export function guardDecideHeld(
  onDecideHeld: (
    threadId: string,
    decisionId: string,
    body: DecideBody,
  ) => Promise<boolean> | void,
): (threadId: string, decisionId: string, body: DecideBody) => Promise<boolean> {
  return async (threadId, decisionId, body) => {
    try {
      const ok = await onDecideHeld(threadId, decisionId, body);
      return ok !== false;
    } catch {
      return false;
    }
  };
}

export interface AutotilePaneData {
  thread: Thread;
  projectName: string;
  msgs: MessagesResponse | null;
  pendingQuestionsCount: number;
  pendingSecretsCount: number;
  hasDraft?: boolean;
  leases?: TrustLease[];
}

export interface AutotileGridProps {
  panes: AutotilePaneData[];
  focusedId: string | null;
  zoomedId: string | null;
  gridClass: AutotileGridClass;
  maxTiles?: number;
  autoFocus: boolean;
  flashTileId?: string | null;
  onFocus: (threadId: string) => void;
  onRemove: (threadId: string) => void;
  onToggleZoom: (threadId: string) => void;
  onToggleAutoFocus: () => void;
  onExitGrid: () => void;
  onDropThread: (threadId: string) => void;
  onDecideHeld: (
    threadId: string,
    decisionId: string,
    body: DecideBody,
  ) => Promise<boolean> | void;
  onRevokeLease?: (threadId: string, leaseId: string) => Promise<void> | void;
  onStopSession: (sessionId: string) => void;
  onReviewChanges?: (threadId: string, filePath?: string) => void;
  /** Shared bottom composer docked to the focused tile */
  composer: ReactNode;
}

/** True when a key event came from a text-entry surface, not the shell. */
function isTypingTarget(target: EventTarget | null): boolean {
  // Pure-Node safe: the globals only exist in a DOM environment, so a null
  // or headless target degrades to "not typing" instead of throwing.
  if (typeof HTMLElement === "undefined") return false;
  if (!(target instanceof HTMLElement)) return false;
  const tag = target.tagName;
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return true;
  return target.isContentEditable;
}

/** Persisted turns render compactly — at most the last few keep the tile fast. */
const PERSISTED_TURNS_RENDERED = 3;

function paneHasAlert(
  pane: AutotilePaneData,
  held: DecisionRecord[],
): boolean {
  return (
    pane.pendingQuestionsCount > 0 ||
    pane.pendingSecretsCount > 0 ||
    held.some((r) => r.status === "pending")
  );
}

/**
 * One tiled thread. Subscribes to its own liveStore slices so a 60 Hz stream
 * in tile 2 never re-renders tile 3 (same isolation contract as
 * LiveTranscript). Rendered through React.memo for the same reason.
 */
const AutotilePane = memo(function AutotilePane({
  pane,
  slot,
  isFocused,
  isZoomed,
  isFlashing,
  onFocus,
  onRemove,
  onToggleZoom,
  onDecideHeld,
  onRevokeLease,
  onStopSession,
  onReviewChanges,
}: {
  pane: AutotilePaneData;
  slot: number;
  isFocused: boolean;
  isZoomed: boolean;
  isFlashing: boolean;
  onFocus: (threadId: string) => void;
  onRemove: (threadId: string) => void;
  onToggleZoom: (threadId: string) => void;
  onDecideHeld: AutotileGridProps["onDecideHeld"];
  onRevokeLease?: AutotileGridProps["onRevokeLease"];
  onStopSession: AutotileGridProps["onStopSession"];
  onReviewChanges?: AutotileGridProps["onReviewChanges"];
}) {
  const thread = pane.thread;
  const live = useThreadLiveStatus(thread.id);
  const transcript = useThreadTranscript(thread.id);
  const [focusToolCall, setFocusToolCall] = useState<{
    callId: string;
    nonce: number;
  } | null>(null);
  const focusToolNonceRef = useRef(0);
  const handleInspectToolCall = useCallback((callId: string) => {
    focusToolNonceRef.current += 1;
    setFocusToolCall({ callId, nonce: focusToolNonceRef.current });
  }, []);
  const handleTileReview = useCallback(
    (filePath?: string) => {
      onReviewChanges?.(thread.id, filePath);
    },
    [onReviewChanges, thread.id],
  );
  const running = live.session !== null;
  const pendingHeld = useMemo(
    () => live.heldRecords.filter((r) => r.status === "pending"),
    [live.heldRecords],
  );
  const hasAlert = paneHasAlert(pane, pendingHeld);
  const failedTurn =
    !running &&
    transcript.stopped !== null &&
    transcript.stopped.reason === "error";

  const dotClass = running
    ? hasAlert
      ? "dot-wait"
      : "dot-live"
    : failedTurn || thread.subagent_status === "failed"
      ? "dot-err"
      : hasAlert
        ? "dot-wait"
        : "dot-ok";

  // Compact tail of persisted turns: newest last, capped, so long threads
  // stay readable and cheap (same pairing contract as App's TurnBlock).
  const persisted = useMemo(() => {
    if (pane.msgs === null) return [];
    return pane.msgs.turns
      .filter((t) => t.state !== "running")
      .slice(-PERSISTED_TURNS_RENDERED)
      .map((turn) => {
        const prompt = pane.msgs === null
          ? ""
          : pane.msgs.messages
              .filter((m) => m.role === "user" && m.turn_id === turn.id)
              .map((m) => m.text)
              .join("\n\n");
        const reply = pane.msgs === null
          ? ""
          : pane.msgs.messages
              .filter((m) => m.role === "assistant" && m.turn_id === turn.id)
              .map((m) => m.text)
              .join("\n\n");
        return {
          id: turn.id,
          sessionId: turn.session_id,
          state: turn.state,
          prompt,
          reply,
          tools: pairToolLines(turn),
          receipt: turn.receipt ?? null,
        };
      });
  }, [pane.msgs]);

  const currentWorktreeHead = pane.msgs?.worktree_head ?? null;
  const liveReceipt = transcript.receipt ?? transcript.done?.receipt ?? null;
  const liveReceiptAlreadyPersisted =
    live.stoppedSessionId !== null &&
    persisted.some(
      (t) =>
        t.sessionId === live.stoppedSessionId &&
        shouldShowTurnReceipt(t.receipt),
    );
  const showLiveReceipt =
    !running &&
    shouldShowTurnReceipt(liveReceipt) &&
    !liveReceiptAlreadyPersisted;
  const liveTurnState: "running" | "finished" | "error" | "stopped" | undefined =
    running
      ? "running"
      : failedTurn
        ? "error"
        : transcript.stopped !== null
          ? String(transcript.stopped.reason) === "finished" ||
            String(transcript.stopped.reason) === "completed"
            ? "finished"
            : "stopped"
          : transcript.done !== null || liveReceipt !== null
            ? "finished"
            : undefined;

  // Guarded so a rejection from the owner (network down, 409) resolves to
  // false instead of escaping HeldCardView's await: the card clears its busy
  // state and the operator's typed form stays in place, exactly like the
  // single-stream path.
  const decide = useCallback(
    async (decisionId: string, body: DecideBody): Promise<boolean> => {
      try {
        const ok = await onDecideHeld(thread.id, decisionId, body);
        return ok !== false;
      } catch {
        return false;
      }
    },
    [onDecideHeld, thread.id],
  );
  const onError = useCallback(() => {}, []);

  const modelPill = live.session?.model ?? thread.model_override ?? thread.harness_id ?? pane.projectName;
  const alertNotices: string[] = [];
  if (pane.pendingQuestionsCount > 0) {
    alertNotices.push(
      `${pane.pendingQuestionsCount} ${pane.pendingQuestionsCount === 1 ? "question" : "questions"} awaiting reply`,
    );
  }
  if (pane.pendingSecretsCount > 0) {
    alertNotices.push(
      `${pane.pendingSecretsCount} secret${pane.pendingSecretsCount === 1 ? "" : "s"} needed`,
    );
  }

  return (
    <section
      className={
        "autotile-pane" +
        (isFocused ? " is-focused" : "") +
        (hasAlert ? " has-alert" : "") +
        (isFlashing ? " is-flashing" : "")
      }
      data-autotile-pane={thread.id}
      data-autotile-focused={isFocused ? "true" : "false"}
      data-autotile-zoomed={isZoomed ? "true" : "false"}
      onClick={() => {
        if (!isFocused) onFocus(thread.id);
      }}
      aria-label={`Tile ${slot}: ${threadDisplayTitle(thread)}`}
    >
      <header className="autotile-head" data-autotile-head>
        <span className="autotile-slot" data-autotile-slot={String(slot)}>
          {slot}
        </span>
        <span className={"dot " + dotClass} aria-hidden />
        <span className="autotile-title" data-autotile-title>
          {threadDisplayTitle(thread)}
        </span>
        <span className="autotile-subpill" title={`${pane.projectName} · ${modelPill}`}>
          {pane.projectName} · {modelPill}
        </span>
        {pane.leases && pane.leases.length > 0 && onRevokeLease && (
          <TrustLeasePill
            threadId={thread.id}
            leases={pane.leases}
            onRevoke={onRevokeLease}
            compact
          />
        )}
        {running && (
          <button
            type="button"
            className="autotile-head-btn autotile-stop"
            data-autotile-stop={live.session?.id}
            title="Stop session"
            onClick={(e) => {
              e.stopPropagation();
              if (live.session !== null) onStopSession(live.session.id);
            }}
          >
            <StopIcon />
          </button>
        )}
        <button
          type="button"
          className="autotile-head-btn"
          data-autotile-zoom-btn={thread.id}
          title={isZoomed ? "Restore tile" : "Zoom tile"}
          onClick={(e) => {
            e.stopPropagation();
            onToggleZoom(thread.id);
          }}
        >
          {isZoomed ? "⤡" : "⤢"}
        </button>
        <button
          type="button"
          className="autotile-head-btn"
          data-autotile-remove={thread.id}
          title="Unpin tile"
          onClick={(e) => {
            e.stopPropagation();
            onRemove(thread.id);
          }}
        >
          ×
        </button>
      </header>

      <div className="autotile-pane-body" data-autotile-body>
        {persisted.map((turn) => (
          <div className="autotile-turn" key={turn.id} data-autotile-turn={turn.id}>
            {turn.prompt !== "" && (
              <div className="autotile-prompt" data-autotile-prompt>
                {turn.prompt}
              </div>
            )}
            {turn.tools.length > 0 && (
              <ToolFold
                tools={turn.tools}
                defaultCollapsed
                focusToolCall={focusToolCall}
                turnState={turn.state}
                checksStatus={turn.receipt?.checks?.status}
              />
            )}
            {turn.reply !== "" && (
              <div className="stream-text md" data-stream-text>
                <Markdown text={turn.reply} />
              </div>
            )}
            {shouldShowTurnReceipt(turn.receipt) && (
              <TurnReceipt
                receipt={turn.receipt}
                currentWorktreeHead={currentWorktreeHead}
                onReviewChanges={onReviewChanges ? handleTileReview : undefined}
                onInspectToolCall={handleInspectToolCall}
              />
            )}
          </div>
        ))}

        {running && <PlanList entries={transcript.plan} />}
        {running && <ThoughtFold text={transcript.thought} />}
        {transcript.tools.length > 0 && (
          <ToolFold
            tools={transcript.tools}
            pinLatest={running}
            defaultCollapsed={!running}
            focusToolCall={focusToolCall}
            turnState={liveTurnState}
            checksStatus={liveReceipt?.checks?.status}
          />
        )}
        {transcript.text !== "" && (
          <div
            className={"stream-text md" + (running ? " is-streaming" : "")}
            data-stream-text
          >
            <Markdown text={transcript.text} />
          </div>
        )}
        {showLiveReceipt && liveReceipt !== null && (
          <TurnReceipt
            receipt={liveReceipt}
            currentWorktreeHead={currentWorktreeHead}
            onReviewChanges={onReviewChanges ? handleTileReview : undefined}
            onInspectToolCall={handleInspectToolCall}
          />
        )}

        {pendingHeld.length > 0 && (
          <div className="autotile-held" data-autotile-held={thread.id}>
            {pendingHeld.map((rec) => (
              <HeldCardView
                key={rec.id}
                rec={rec}
                onDecide={decide}
                onError={onError}
              />
            ))}
          </div>
        )}

        {alertNotices.map((notice) => (
          <div className="autotile-notice" key={notice} data-autotile-notice>
            {notice}
          </div>
        ))}

        {!running && persisted.length === 0 && transcript.text === "" && (
          <div className="autotile-empty" data-autotile-empty>
            No turns yet — drop this thread's stream here or start a turn.
          </div>
        )}
      </div>
    </section>
  );
});

/**
 * Multi-Stream Autotile Cockpit: up to 8 live threads tiled full-bleed in
 * the center column, with a shared composer docked to the focused tile.
 *
 * The grid is pure presentational state: the owner (App, Wave 2) supplies
 * panes/focus/zoom and receives every interaction through callbacks. Layout
 * density is chosen by the caller (`gridClass`); this component never
 * recomputes it, so Wave 1A's state engine stays the single source of truth.
 */
export function AutotileGrid(props: AutotileGridProps) {
  const {
    panes,
    focusedId,
    zoomedId,
    gridClass,
    maxTiles = MAX_TILES_DEFAULT,
    autoFocus,
    flashTileId = null,
    onFocus,
    onRemove,
    onToggleZoom,
    onToggleAutoFocus,
    onExitGrid,
    onDropThread,
    onDecideHeld,
    onRevokeLease,
    onStopSession,
    onReviewChanges,
    composer,
  } = props;

  const [dragOver, setDragOver] = useState(false);
  const dragDepth = useRef(0);

  const readDroppedThreadId = (e: DragEvent): string | null => {
    const primary = e.dataTransfer.getData(AUTOTILE_DRAG_MIME);
    if (primary.trim() !== "") return primary.trim();
    const fallback = e.dataTransfer.getData("text/plain");
    return fallback.trim() !== "" ? fallback.trim() : null;
  };

  // Keyboard shortcuts. Handlers live in a ref so the listener binds once
  // and never captures stale pane state between Alt presses. The listener
  // registers in the CAPTURE phase (window, capture=true) so claimed chords
  // are consumed before App's bubble-phase `modeForAltKey` listener fires:
  // otherwise Alt+1..4/Alt+Z would yank the operator out of Projects mode
  // into Chat/Design/Tomte mid-grid. stopImmediatePropagation covers every
  // later window/document listener too.
  const shortcuts = useRef({ panes, focusedId, zoomedId, onFocus, onToggleZoom });
  shortcuts.current = { panes, focusedId, zoomedId, onFocus, onToggleZoom };
  useEffect(() => {
    if (typeof window === "undefined") return;
    const onKey = (e: KeyboardEvent): void => {
      const {
        panes: ps,
        focusedId: fid,
        zoomedId: zid,
        onFocus: fo,
        onToggleZoom: tz,
      } = shortcuts.current;
      const claim = (): void => {
        e.preventDefault();
        e.stopPropagation();
        e.stopImmediatePropagation();
      };
      if (e.key === "Escape") {
        // Escape only unzooms while a tile is actually zoomed; a plain
        // Escape (or one typed inside an input) falls through untouched.
        if (zid !== null) {
          claim();
          tz(zid);
        }
        return;
      }
      if (!e.altKey) return;
      if (autotileShortcutMatch(e, e.target)) {
        const code = e.code !== undefined && /^Digit([1-8])$/.test(e.code)
          ? e.code
          : e.key >= "1" && e.key <= "8"
            ? `Digit${e.key}`
            : "";
        if (code !== "") {
          const idx = Number(code.slice("Digit".length)) - 1;
          const pane = ps[idx];
          if (pane !== undefined) {
            claim();
            fo(pane.thread.id);
          }
          return;
        }
        if (fid !== null) {
          claim();
          tz(fid);
        }
        return;
      }
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, []);

  const focusedPane = useMemo(
    () => panes.find((p) => p.thread.id === focusedId) ?? null,
    [panes, focusedId],
  );
  const focusedSlot = focusedPane !== null ? panes.indexOf(focusedPane) + 1 : null;

  const visiblePanes = zoomedId !== null
    ? panes.filter((p) => p.thread.id === zoomedId)
    : panes;

  return (
    <div className="autotile-shell" data-autotile-root>
      <div className="autotile-toolbar" data-autotile-toolbar>
        <span className="autotile-count-chip" data-autotile-count>
          {panes.length} / {maxTiles} tiled
        </span>
        <button
          type="button"
          className={
            "autotile-toolbar-btn autotile-autofocus-btn" +
            (autoFocus ? " is-on" : "")
          }
          data-autotile-autofocus
          data-on={autoFocus ? "true" : "false"}
          aria-pressed={autoFocus}
          onClick={onToggleAutoFocus}
        >
          Auto-focus: {autoFocus ? "On" : "Off"}
        </button>
        {zoomedId !== null && (
          <button
            type="button"
            className="autotile-zoom-chip"
            data-autotile-zoom-chip
            title="Exit zoom"
            onClick={() => onToggleZoom(zoomedId)}
          >
            Zoomed · Esc
          </button>
        )}
        {dragOver && (
          <span className="autotile-drop-hint" data-autotile-drop-hint>
            drop to tile a thread
          </span>
        )}
        <button
          type="button"
          className="autotile-toolbar-btn"
          data-autotile-exit
          onClick={onExitGrid}
        >
          {gridClass === "cols-1" && zoomedId === null
            ? "Single view"
            : "Exit grid"}
        </button>
      </div>

      <div
        className={"autotile-body autotile-dropzone" + (dragOver ? " is-over" : "")}
        data-autotile-dropzone
        onDragOver={(e) => {
          e.preventDefault();
          e.dataTransfer.dropEffect = "move";
        }}
        onDragEnter={(e) => {
          e.preventDefault();
          dragDepth.current += 1;
          setDragOver(true);
        }}
        onDragLeave={() => {
          dragDepth.current = Math.max(0, dragDepth.current - 1);
          if (dragDepth.current === 0) setDragOver(false);
        }}
        onDrop={(e) => {
          e.preventDefault();
          dragDepth.current = 0;
          setDragOver(false);
          const tid = readDroppedThreadId(e);
          if (tid !== null) onDropThread(tid);
        }}
      >
        {dragOver && (
          <div className="autotile-drop-overlay" data-autotile-drop-overlay>
            <span className="autotile-drop-banner">
              Release to tile this thread
            </span>
          </div>
        )}

        <div
          className={
            "autotile-grid " +
            gridClass +
            (zoomedId !== null ? " is-zoomed" : "")
          }
          data-autotile-grid={gridClass}
        >
          {visiblePanes.map((pane, i) => (
            <AutotilePane
              key={pane.thread.id}
              pane={pane}
              slot={zoomedId !== null ? panes.indexOf(pane) + 1 : i + 1}
              isFocused={pane.thread.id === focusedId}
              isZoomed={pane.thread.id === zoomedId}
              isFlashing={pane.thread.id === flashTileId}
              onFocus={onFocus}
              onRemove={onRemove}
              onToggleZoom={onToggleZoom}
              onDecideHeld={onDecideHeld}
              onRevokeLease={onRevokeLease}
              onStopSession={onStopSession}
              onReviewChanges={onReviewChanges}
            />
          ))}
        </div>
      </div>

      <div className="autotile-composer-dock" data-autotile-composer-dock>
        <div className="autotile-composer-head" data-autotile-composer-head>
          {focusedPane !== null ? (
            <span className="autotile-composer-target" data-autotile-composer-target>
              Focused target: → [{focusedSlot}] {threadDisplayTitle(focusedPane.thread)}
            </span>
          ) : (
            <span className="autotile-composer-target" data-autotile-composer-target>
              Focused target: —
            </span>
          )}
          {focusedPane?.hasDraft === true && (
            <span className="autotile-draft-chip" data-autotile-draft-chip>
              draft saved
            </span>
          )}
          <span className="autotile-kbd-hint">
            Alt+1..8 focus · Alt+Z zoom · Esc unzoom
          </span>
        </div>
        {composer}
      </div>
    </div>
  );
}
