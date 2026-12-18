// Tomte Stage Grid — Wave 1 / Lane 2.
//
// Self-contained stage surface: toolbar, drag-and-drop dropzone, animated
// Tomte tiles with live transcript strips, hold-approval bars, keyboard
// shortcuts (Alt+1..8, Alt+Z, Esc), and a docked composer slot. Wave 2 mounts
// it inside TomteWorkspace.tsx; nothing here imports the workspace.
import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type MouseEvent as ReactMouseEvent,
} from "react";
import { CloseXIcon, ExpandArrowsIcon } from "./appIcons";
import { autotileShortcutMatch } from "./AutotileGrid";
import { Markdown } from "./markdown";
import { MenuIcon } from "./ui";
import { Tomte, TomteMoodDot } from "./TomteAvatar";
import { firstName, tomteIdentityVars } from "./tomteIdentity";
import type { TomteMood } from "./tomte";
import {
  TOMTE_DRAG_MIME,
  computeTomteStageLayout,
  formatStageCountLabel,
  isTomteDragEvent,
} from "./tomteStageState";
import { useStickToBottom } from "./useStickToBottom";
import "./tomteStage.css";

export { isTomteDragEvent };

export interface TomteStageTileData {
  id: string;
  name: string;
  role: string;
  mood: TomteMood;
  model: string;
  voice?: string;
  paused: boolean;
  evidenceChip?: string;
  blurb?: string;
  running: boolean;
  speaking?: boolean;
  pendingHolds: Array<{ id: string; summary: string; toolName?: string }>;
  pendingQuestionsCount: number;
  recentMessages: Array<{ id: string; role: string; text: string; kind?: string }>;
}

export interface TomteStageGridProps {
  tiles: TomteStageTileData[];
  focusedId: string | null;
  zoomedId: string | null;
  autoFocus: boolean;
  flashId?: string | null;
  voiceAvailable?: boolean;
  onFocus: (tomteId: string) => void;
  onRemove: (tomteId: string) => void;
  onToggleZoom: (tomteId: string) => void;
  onToggleAutoFocus: () => void;
  onDropTomte: (tomteId: string) => void;
  /** Leave tiled mode back to the single-Tomte inspector (AutotileGrid parity). */
  onExitGrid?: () => void;
  onRunNow?: (tomteId: string) => void;
  onTogglePause?: (tomteId: string) => void;
  /** Switch to the full Tomte detail/soul/skills/schedule inspector. */
  onOpenDetail?: (tomteId: string) => void;
  onSpeakPreview?: (tomteId: string) => void;
  onApproveHold?: (tomteId: string, holdId: string) => void;
  onDenyHold?: (tomteId: string, holdId: string) => void;
  /** Drag-to-reorder a tile onto another tile's position. */
  onReorder?: (fromId: string, toId: string) => void;
  /** Ref-based fallback carrier for rail→stage drops (synthetic-safe). */
  onStageDragRef?: { current: string | null };
  /** Mobile: open the app-level rail drawer (phone has no visible rail). */
  onOpenMobileRail?: () => void;
  composer?: React.ReactNode;
}

export function TomteStageGrid({
  tiles,
  focusedId,
  zoomedId,
  autoFocus,
  flashId = null,
  voiceAvailable = false,
  onFocus,
  onRemove,
  onToggleZoom,
  onToggleAutoFocus,
  onDropTomte,
  onExitGrid,
  onRunNow,
  onTogglePause,
  onOpenDetail,
  onSpeakPreview,
  onApproveHold,
  onDenyHold,
  onReorder,
  onStageDragRef,
  onOpenMobileRail,
  composer,
}: TomteStageGridProps) {
  const [dragOver, setDragOver] = useState(false);
  // Depth-counted dragenter/dragleave (AutotileGrid parity): nested tile
  // boundaries must not flicker the drop overlay off and on again.
  const dragDepth = useRef(0);
  // Tile-reorder bookkeeping: a tile dragged over another tile reorders on
  // drop instead of dropping the rail payload.
  const tileDragIdRef = useRef<string | null>(null);
  const [reorderOverId, setReorderOverId] = useState<string | null>(null);

  // Keyboard shortcuts (AutotileGrid parity): ref-held state + window CAPTURE
  // listener so claimed Alt+1..8 / Alt+Z / Esc chords are consumed before
  // App's bubble-phase mode-switcher fires. Respects macOS Option codes and
  // typing inside inputs/modals via autotileShortcutMatch.
  const shortcuts = useRef({ tiles, focusedId, zoomedId, onFocus, onToggleZoom });
  shortcuts.current = { tiles, focusedId, zoomedId, onFocus, onToggleZoom };
  useEffect(() => {
    if (typeof window === "undefined") return;
    const onKey = (e: KeyboardEvent): void => {
      const {
        tiles: ts,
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
        if (zid !== null) {
          claim();
          tz(zid);
        }
        return;
      }
      if (!e.altKey) return;
      if (autotileShortcutMatch(e, e.target)) {
        const code =
          e.code !== undefined && /^Digit([1-8])$/.test(e.code)
            ? e.code
            : e.key >= "1" && e.key <= "8"
              ? `Digit${e.key}`
              : "";
        if (code !== "") {
          const idx = Number(code.slice("Digit".length)) - 1;
          const tile = ts[idx];
          if (tile !== undefined) {
            claim();
            fo(tile.id);
          }
          return;
        }
        if (fid !== null) {
          claim();
          tz(fid);
        }
      }
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, []);

  // Cancelling a rail or tile drag with Escape while hovering .tsg-stage fires
  // window `dragend` without `drop`; always clear overlay and reorder state.
  useEffect(() => {
    if (typeof window === "undefined") return;
    const onDragEnd = (): void => {
      dragDepth.current = 0;
      tileDragIdRef.current = null;
      setDragOver(false);
      setReorderOverId(null);
    };
    window.addEventListener("dragend", onDragEnd);
    return () => window.removeEventListener("dragend", onDragEnd);
  }, []);

  const layout = computeTomteStageLayout(tiles.length, zoomedId !== null);

  // Read the dragged Tomte id from the transfer, falling back to the App-owned
  // ref (synthetic drags and stripped dataTransfer still land correctly).
  const readDroppedTomteId = useCallback(
    (e: React.DragEvent<HTMLDivElement>): string => {
      let fromTransfer = "";
      try {
        fromTransfer = e.dataTransfer.getData(TOMTE_DRAG_MIME);
      } catch {
        fromTransfer = "";
      }
      if (fromTransfer !== "") return fromTransfer;
      const refId = onStageDragRef?.current;
      return typeof refId === "string" ? refId : "";
    },
    [onStageDragRef],
  );

  const handleDrop = useCallback(
    (e: React.DragEvent<HTMLDivElement>) => {
      dragDepth.current = 0;
      setDragOver(false);

      // An internal tile drag NEVER falls through to onDropTomte (which would
      // un-zoom and flash on a self-drop).
      const fromId = tileDragIdRef.current;
      const targetId = reorderOverId;
      tileDragIdRef.current = null;
      setReorderOverId(null);
      if (fromId !== null) {
        e.preventDefault();
        if (
          onReorder !== undefined &&
          targetId !== null &&
          targetId !== fromId
        ) {
          onReorder(fromId, targetId);
        }
        return;
      }

      // Ref fallback OR MIME: Chromium can strip dataTransfer on drop, so a
      // valid rail Tomte drag must never be silently ignored.
      if (onStageDragRef?.current === null && !isTomteDragEvent(e.dataTransfer)) {
        return;
      }
      e.preventDefault();
      const id = readDroppedTomteId(e);
      if (id !== "") onDropTomte(id);
    },
    [onDropTomte, onReorder, reorderOverId, readDroppedTomteId, onStageDragRef],
  );

  const anyZoomed = zoomedId !== null;
  const visibleTiles =
    zoomedId !== null ? tiles.filter((t) => t.id === zoomedId) : tiles;

  return (
    <div
      className={"tsg" + (anyZoomed ? " tsg-zoomed" : "")}
      data-layout={layout.className}
    >
      <div className="tsg-toolbar">
        {onOpenMobileRail ? (
          <button
            type="button"
            className="icon-btn mobile-only"
            aria-label="open tomte menu"
            data-tomte-stage-mobile-menu
            onClick={onOpenMobileRail}
          >
            <MenuIcon />
          </button>
        ) : null}
        <span className="tsg-count-chip" data-tomte-stage-count>
          {formatStageCountLabel(tiles.length)}
        </span>
        <button
          type="button"
          className="tsg-toolbar-btn"
          title={anyZoomed ? "Unzoom tile (Alt+Z)" : "Zoom the focused tile (Alt+Z)"}
          disabled={focusedId === null && zoomedId === null}
          onClick={() => {
            const target = zoomedId ?? focusedId;
            if (target !== null) onToggleZoom(target);
          }}
        >
          {anyZoomed ? "Unzoom" : "Zoom"} <kbd>Alt+Z</kbd>
        </button>
        {anyZoomed ? (
          <button
            type="button"
            className="tsg-zoom-chip"
            data-tomte-stage-zoom-chip
            onClick={() => onToggleZoom(zoomedId as string)}
          >
            Zoomed — Esc to unzoom
          </button>
        ) : null}
        <button
          type="button"
          role="switch"
          aria-checked={autoFocus}
          className={"tsg-autofocus" + (autoFocus ? " is-on" : "")}
          data-tomte-stage-autofocus
          title="Auto-focus follows new stage activity"
          onClick={onToggleAutoFocus}
        >
          <span className="tsg-autofocus-track" aria-hidden="true">
            <span className="tsg-autofocus-thumb" />
          </span>
          <span className="tsg-autofocus-label">Auto-focus</span>
        </button>
        <span className="tsg-hint">Alt+1–{Math.min(tiles.length, 8) || 8} to focus</span>
        {onExitGrid !== undefined && (
          <button
            type="button"
            className="tsg-toolbar-btn"
            data-tomte-stage-exit
            onClick={onExitGrid}
          >
            Exit grid
          </button>
        )}
      </div>

      <div
        className="tsg-stage"
        onDragOver={(e) => {
          // Accept rail drags AND tile reorders; a tile drag over a tile wins.
          // Ref fallback OR MIME: MIME stripping must not kill valid drags.
          const overTile = tileDragIdRef.current !== null;
          const overRail = onStageDragRef?.current !== null;
          if (!overTile && !overRail && !isTomteDragEvent(e.dataTransfer)) return;
          e.preventDefault();
          try {
            e.dataTransfer.dropEffect = "move";
          } catch {
            // Synthetic drags may not allow dropEffect.
          }
        }}
        onDragEnter={(e) => {
          // Internal tile reorders use per-tile .is-reorder-over outlines only
          // — never the full-stage "Drop to stage this Tomte" overlay.
          if (tileDragIdRef.current !== null) return;
          if (
            onStageDragRef?.current === null &&
            !isTomteDragEvent(e.dataTransfer)
          ) {
            return;
          }
          e.preventDefault();
          dragDepth.current += 1;
          setDragOver(true);
        }}
        onDragLeave={() => {
          if (tileDragIdRef.current !== null) return;
          dragDepth.current = Math.max(0, dragDepth.current - 1);
          if (dragDepth.current === 0) setDragOver(false);
        }}
        onDrop={handleDrop}
      >
        <div
          className={
            "tsg-grid " + layout.className + (anyZoomed ? " is-zoomed" : "")
          }
        >
          {visibleTiles.length === 0 ? (
            <div className="tsg-empty">
              Drag a Tomte here to put it on Stage (1–8 tiles).
            </div>
          ) : (
            visibleTiles.map((tile) => (
              <StageTile
                key={tile.id}
                tile={tile}
                slot={tiles.indexOf(tile) + 1}
                focused={tile.id === focusedId}
                zoomed={tile.id === zoomedId}
                flashing={tile.id === flashId}
                compact={layout.rows >= 2 && !anyZoomed}
                voiceAvailable={voiceAvailable}
                onFocus={onFocus}
                onRemove={onRemove}
                onToggleZoom={onToggleZoom}
                onRunNow={onRunNow}
                onTogglePause={onTogglePause}
                onOpenDetail={onOpenDetail}
                onSpeakPreview={onSpeakPreview}
                onApproveHold={onApproveHold}
                onDenyHold={onDenyHold}
                reorderOver={
                  tile.id === reorderOverId &&
                  tileDragIdRef.current !== null &&
                  tileDragIdRef.current !== tile.id
                }
                onTileDragStart={(id) => {
                  tileDragIdRef.current = id;
                }}
                onTileDragEnter={(id) => {
                  if (tileDragIdRef.current !== null) setReorderOverId(id);
                }}
                onTileDragEnd={() => {
                  tileDragIdRef.current = null;
                  setReorderOverId(null);
                  dragDepth.current = 0;
                  setDragOver(false);
                }}
              />
            ))
          )}
        </div>
        {dragOver ? (
          <div className="tsg-drop-overlay" aria-hidden="true">
            Drop to stage this Tomte
          </div>
        ) : null}
      </div>

      {composer != null ? <div className="tsg-composer">{composer}</div> : null}
    </div>
  );
}

function StageTile({
  tile,
  slot,
  focused,
  zoomed,
  flashing,
  compact,
  voiceAvailable,
  onFocus,
  onRemove,
  onToggleZoom,
  onRunNow,
  onTogglePause,
  onOpenDetail,
  onSpeakPreview,
  onApproveHold,
  onDenyHold,
  reorderOver,
  onTileDragStart,
  onTileDragEnter,
  onTileDragEnd,
}: {
  tile: TomteStageTileData;
  slot: number;
  focused: boolean;
  zoomed: boolean;
  flashing: boolean;
  compact: boolean;
  voiceAvailable: boolean;
  onFocus: (id: string) => void;
  onRemove: (id: string) => void;
  onToggleZoom: (id: string) => void;
  onRunNow?: (id: string) => void;
  onTogglePause?: (id: string) => void;
  onOpenDetail?: (id: string) => void;
  onSpeakPreview?: (id: string) => void;
  onApproveHold?: (id: string, holdId: string) => void;
  onDenyHold?: (id: string, holdId: string) => void;
  /** This tile is the drop target of a tile reorder. */
  reorderOver?: boolean;
  onTileDragStart?: (id: string) => void;
  onTileDragEnter?: (id: string) => void;
  onTileDragEnd?: () => void;
}) {
  const moodLabel =
     tile.mood === "needs" ? "needs you" : tile.mood;
  const spriteSize = zoomed ? 96 : compact ? 56 : 80;
  const recentLimit = zoomed || !compact ? 12 : 6;
  const visibleMessages = tile.recentMessages.slice(-recentLimit);
  const lastVisibleMessage =
    visibleMessages.length > 0
      ? visibleMessages[visibleMessages.length - 1]
      : null;
  // Overflow menu state must be declared before any hook below (Rules of Hooks).
  const [menuOpen, setMenuOpen] = useState(false);

  // Overflow action menu (P1-5b): narrow tiles keep only Zoom + Close on the
  // header; Run Round / Pause-Resume / Open Inspector tuck into a labeled
  // ⋯ menu. Escape closes and returns focus to the trigger; outside clicks
  // close quietly.
  const overflowActions: Array<{
    label: string;
    run: (ev: ReactMouseEvent<HTMLButtonElement>) => void;
  }> = [];
  if (onRunNow) {
    overflowActions.push({
      label: "Run Round",
      run: (ev) => {
        ev.stopPropagation();
        onRunNow(tile.id);
      },
    });
  }
  if (onTogglePause) {
    overflowActions.push({
      label: tile.paused ? "Resume" : "Pause",
      run: (ev) => {
        ev.stopPropagation();
        onTogglePause(tile.id);
      },
    });
  }
  if (onOpenDetail) {
    overflowActions.push({
      label: "Open Inspector",
      run: (ev) => {
        ev.stopPropagation();
        onOpenDetail(tile.id);
      },
    });
  }
  const overflowOpen = overflowActions.length > 0 && menuOpen;
  const overflowTriggerRef = useRef<HTMLButtonElement | null>(null);
  const overflowMenuRef = useRef<HTMLDivElement | null>(null);
  const closeOverflow = useCallback(
    (returnFocus: boolean) => {
      setMenuOpen(false);
      if (returnFocus) overflowTriggerRef.current?.focus();
    },
    [],
  );
  // Arrow-key navigation between menu items; Escape closes and restores focus.
  const handleMenuKeyDown = useCallback(
    (e: ReactKeyboardEvent<HTMLDivElement>) => {
      if (e.key === "Escape") {
        e.stopPropagation();
        closeOverflow(true);
        return;
      }
      if (e.key !== "ArrowDown" && e.key !== "ArrowUp") return;
      const items = overflowMenuRef.current?.querySelectorAll(
        'button[role="menuitem"]',
      );
      if (items === undefined || items.length === 0) return;
      e.preventDefault();
      e.stopPropagation();
      const list = Array.from(
        items as NodeListOf<HTMLButtonElement>,
      );
      const idx = list.indexOf(document.activeElement as HTMLButtonElement);
      const next =
        e.key === "ArrowDown"
          ? (idx + 1) % list.length
          : (idx - 1 + list.length) % list.length;
      list[next]?.focus();
    },
    [closeOverflow],
  );
  useEffect(() => {
    if (!menuOpen) return;
    const onPointerDown = (e: globalThis.PointerEvent): void => {
      const t = e.target as Node | null;
      if (t === null) return;
      const root = overflowMenuRef.current;
      if (root !== null && root.contains(t)) return;
      const trigger = overflowTriggerRef.current;
      if (trigger !== null && trigger.contains(t)) return;
      setMenuOpen(false);
    };
    document.addEventListener("pointerdown", onPointerDown, true);
    return () => document.removeEventListener("pointerdown", onPointerDown, true);
  }, [menuOpen]);

  const {
    scrollRef: bodyScrollRef,
    onScroll: handleBodyScroll,
    pinToBottom: pinBodyToBottom,
  } = useStickToBottom<HTMLDivElement>(
    true,
    [
      tile.id,
      zoomed,
      compact,
      visibleMessages.length,
      lastVisibleMessage?.id,
      lastVisibleMessage?.text.length,
      tile.pendingHolds.length,
      tile.evidenceChip,
    ],
    [tile.id],
  );

  // Snap back to the bottom if the user scrolled up and then sent a new
  // message to this tile, without yanking on incoming assistant/round updates.
  const prevTailRef = useRef<{ tileId: string; lastId: string | null }>({
    tileId: tile.id,
    lastId: lastVisibleMessage?.id ?? null,
  });
  useEffect(() => {
    const prev = prevTailRef.current;
    const nextLastId = lastVisibleMessage?.id ?? null;
    prevTailRef.current = { tileId: tile.id, lastId: nextLastId };
    if (
      prev.tileId !== tile.id ||
      nextLastId === null ||
      prev.lastId === nextLastId
    ) {
      return;
    }
    const prevIdx =
      prev.lastId !== null
        ? visibleMessages.findIndex((m) => m.id === prev.lastId)
        : -1;
    const newlyAppended =
      prevIdx >= 0 ? visibleMessages.slice(prevIdx + 1) : visibleMessages;
    if (newlyAppended.some((m) => m.role === "user")) {
      pinBodyToBottom();
    }
  }, [tile.id, lastVisibleMessage?.id, visibleMessages, pinBodyToBottom]);

  const visibleHolds = zoomed ? tile.pendingHolds : tile.pendingHolds.slice(0, 2);
  return (
    <div
      className={
        "tsg-tile" +
        (focused ? " is-focused" : "") +
        (zoomed ? " is-zoomed" : "") +
        (flashing ? " is-flash" : "") +
        (tile.running ? " is-running" : "") +
        (reorderOver ? " is-reorder-over" : "")
      }
      data-tomte-id={tile.id}
      data-tomte-focused={focused ? "true" : "false"}
      data-tomte-zoomed={zoomed ? "true" : "false"}
      style={tomteIdentityVars(tile.id)}
      onDragEnter={() => onTileDragEnter?.(tile.id)}
      onClick={() => {
        if (!focused) onFocus(tile.id);
      }}
      tabIndex={0}
      role="group"
      aria-label={`Stage slot ${slot}: ${tile.name}`}
      onKeyDown={(e) => {
        if (e.target !== e.currentTarget) return;
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault();
          onFocus(tile.id);
        }
      }}
    >
      <div
        className="tsg-tile-head"
        draggable
        onDragStart={(ev) => {
          onTileDragStart?.(tile.id);
          try {
            ev.dataTransfer.setData(TOMTE_DRAG_MIME, tile.id);
            ev.dataTransfer.effectAllowed = "move";
          } catch {
            // Synthetic drag (tests): the ref still carries the id.
          }
        }}
        onDragEnd={() => onTileDragEnd?.()}
      >
        <span className="tsg-slot-badge">#{slot}</span>
        <TomteMoodDot mood={tile.mood} />
        <span className="tsg-name" title={tile.name}>
          {tile.name}
        </span>
        <span className="tsg-role" title={tile.role}>
          {tile.role}
        </span>
        <span className="tsg-model-badge" title={tile.model}>
          {tile.model}
        </span>
        <span className="tsg-head-actions">
          {overflowActions.length > 0 ? (
            <>
              <button
                type="button"
                className="tsg-icon-btn tsg-overflow-trigger"
                ref={overflowTriggerRef}
                data-tsg-overflow={tile.id}
                aria-haspopup="menu"
                aria-expanded={overflowOpen}
                title="More actions"
                aria-label={`More actions for ${tile.name}`}
                onClick={(e) => {
                  e.stopPropagation();
                  setMenuOpen((v) => !v);
                }}
                onKeyDown={(e) => {
                  if (e.key === "Escape" && menuOpen) {
                    e.stopPropagation();
                    closeOverflow(true);
                  }
                }}
              >
                <span aria-hidden="true">⋯</span>
              </button>
              {overflowOpen ? (
                <div
                  className="tsg-overflow-menu"
                  role="menu"
                  aria-label={`Actions for ${tile.name}`}
                  ref={overflowMenuRef}
                  onClick={(e) => e.stopPropagation()}
                  onKeyDown={handleMenuKeyDown}
                >
                  {overflowActions.map((action) => (
                    <button
                      key={action.label}
                      type="button"
                      role="menuitem"
                      className="tsg-overflow-item"
                      onClick={(e) => {
                        setMenuOpen(false);
                        action.run(e);
                      }}
                    >
                      {action.label}
                    </button>
                  ))}
                </div>
              ) : null}
            </>
          ) : null}
          <button
            type="button"
            className="tsg-icon-btn"
            data-tomte-zoom-btn={tile.id}
            data-tsg-zoom={tile.id}
            title={zoomed ? "Unzoom (Alt+Z)" : "Zoom (Alt+Z)"}
            onClick={(e) => {
              e.stopPropagation();
              onToggleZoom(tile.id);
            }}
          >
            <ExpandArrowsIcon />
          </button>
          <button
            type="button"
            className="tsg-icon-btn tsg-close"
            data-tsg-close={tile.id}
            title="Remove from Stage"
            onClick={(e) => {
              e.stopPropagation();
              onRemove(tile.id);
            }}
          >
            <CloseXIcon />
          </button>
        </span>
      </div>

      <div className="tsg-hero">
        <Tomte
          mood={tile.mood}
          speaking={tile.speaking}
          size={spriteSize}
          className="tsg-tomte"
          identityId={tile.id}
        />
        <div className="tsg-hero-meta">
          <span className={"tsg-mood-pill tsg-mood-" + tile.mood}>{moodLabel}</span>
          {tile.speaking ? (
            <span className="tsg-speaking-tag" title={tile.voice ?? "speaking"}>
              speaking
              <span className="tsg-eq" aria-hidden="true">
                <span className="tsg-eq-bar" />
                <span className="tsg-eq-bar" />
                <span className="tsg-eq-bar" />
              </span>
            </span>
          ) : tile.voice != null && voiceAvailable ? (
            <button
              type="button"
              className="tsg-voice-tag"
              title="Preview voice"
              onClick={
                onSpeakPreview
                  ? (e) => {
                      e.stopPropagation();
                      onSpeakPreview(tile.id);
                    }
                  : undefined
              }
            >
              {tile.voice}
            </button>
          ) : null}
          {tile.paused ? <span className="tsg-paused-tag">paused</span> : null}
          {tile.pendingQuestionsCount > 0 ? (
            <span className="tsg-alert-tag tsg-alert-question">
              {tile.pendingQuestionsCount} question{tile.pendingQuestionsCount === 1 ? "" : "s"}
            </span>
          ) : null}
        </div>
      </div>

      <div
        className="tsg-body"
        ref={bodyScrollRef}
        onScroll={handleBodyScroll}
      >
        {visibleMessages.length > 0 ? (
          <div className="tsg-transcript" aria-label="Recent activity">
            {visibleMessages.map((m) => {
              const kind = m.kind ?? m.role;
              const lineClass =
                kind === "user"
                  ? "tsg-line-user"
                  : kind === "round" || kind === "log"
                    ? "tsg-line-round"
                    : kind === "error"
                      ? "tsg-line-error"
                      : "tsg-line-assistant";
              // Human identity, not raw protocol labels: the Tomte's first
              // name (assistant lines) or "You" (operator lines).
              const lineSpeaker =
                kind === "user" ? "You" : firstName(tile.name);
              return (
                <div key={m.id} className={`tsg-line ${lineClass}`}>
                  <span className="tsg-line-role">{lineSpeaker}</span>
                  <span className="tsg-line-text">
                    <Markdown text={m.text} />
                  </span>
                </div>
              );
            })}
          </div>
        ) : (
          <div className="tsg-empty-transcript">No recent talk yet.</div>
        )}
      </div>

      {tile.pendingHolds.length > 0 ? (
        <div className="tsg-holds">
          {visibleHolds.map((h) => (
            <div key={h.id} className="tsg-hold">
              <span className="tsg-hold-text" title={h.toolName ? `${h.toolName}: ${h.summary}` : h.summary}>
                {h.toolName ? `${h.toolName} · ` : ""}
                {h.summary}
              </span>
              {onApproveHold ? (
                <button
                  type="button"
                  className="tsg-hold-btn tsg-hold-approve"
                  onClick={(e) => {
                    e.stopPropagation();
                    onApproveHold(tile.id, h.id);
                  }}
                >
                  Approve
                </button>
              ) : null}
              {onDenyHold ? (
                <button
                  type="button"
                  className="tsg-hold-btn tsg-hold-deny"
                  onClick={(e) => {
                    e.stopPropagation();
                    onDenyHold(tile.id, h.id);
                  }}
                >
                  Deny
                </button>
              ) : null}
            </div>
          ))}
          {!zoomed && tile.pendingHolds.length > 2 ? (
            <div className="tsg-hold-more">+{tile.pendingHolds.length - 2} more held</div>
          ) : null}
        </div>
      ) : null}

      {tile.evidenceChip ? (
        <div className="tsg-evidence" title={tile.evidenceChip}>
          {tile.evidenceChip}
        </div>
      ) : null}
    </div>
  );
}