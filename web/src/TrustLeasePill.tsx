import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { createPortal } from "react-dom";
import type { TrustLease } from "./api";
import { pruneExpiredLeases } from "./trustLeaseState";

export interface PopoverRect {
  top: number;
  bottom: number;
  left: number;
  right: number;
}

export interface PopoverViewport {
  width: number;
  height: number;
}

export interface PopoverPosition {
  top: number;
  left: number;
  maxWidth: number;
  maxHeight: number;
}

const POPOVER_MARGIN = 8;
const POPOVER_GAP = 6;
const POPOVER_DEFAULT_WIDTH = 320;
const POPOVER_DEFAULT_HEIGHT = 220;
const POPOVER_MAX_HEIGHT = 320;

/**
 * Computes fixed viewport coordinates for the trust-lease audit popover so it
 * stays clamped inside narrow/short mobile and desktop viewports and never
 * overflows or gets clipped by overflow-scrolling thread headers.
 */
export function computePopoverPosition(
  anchorRect: PopoverRect,
  viewport: PopoverViewport,
  popoverSize: { width?: number; height?: number } = {},
): PopoverPosition {
  const vw = Math.max(0, viewport.width);
  const vh = Math.max(0, viewport.height);
  const availW = Math.max(0, vw - POPOVER_MARGIN * 2);
  const availH = Math.max(0, vh - POPOVER_MARGIN * 2);
  const maxWidth = Math.min(380, availW);
  const maxHeight = Math.min(POPOVER_MAX_HEIGHT, availH);
  const popW = Math.min(popoverSize.width ?? POPOVER_DEFAULT_WIDTH, maxWidth);
  const popH = Math.min(popoverSize.height ?? POPOVER_DEFAULT_HEIGHT, maxHeight);

  // Align right edge with anchor by default, then clamp strictly within viewport.
  const desiredLeft = anchorRect.right - popW;
  const maxLeft = Math.max(POPOVER_MARGIN, vw - popW - POPOVER_MARGIN);
  const left = Math.min(Math.max(POPOVER_MARGIN, desiredLeft), maxLeft);

  // Place below the pill if it fits, otherwise flip above, then clamp.
  let desiredTop = anchorRect.bottom + POPOVER_GAP;
  if (
    desiredTop + popH > vh - POPOVER_MARGIN &&
    anchorRect.top - popH - POPOVER_GAP >= POPOVER_MARGIN
  ) {
    desiredTop = anchorRect.top - popH - POPOVER_GAP;
  }
  const maxTop = Math.max(POPOVER_MARGIN, vh - popH - POPOVER_MARGIN);
  const top = Math.min(Math.max(POPOVER_MARGIN, desiredTop), maxTop);

  return {
    top: Math.round(top),
    left: Math.round(left),
    maxWidth: Math.round(maxWidth),
    maxHeight: Math.round(maxHeight),
  };
}

export function formatLeaseRemaining(
  expiresAt: string,
  nowMs: number = Date.now(),
): string {
  const expMs = Date.parse(expiresAt);
  if (Number.isNaN(expMs)) return "";
  const diffSec = Math.max(0, Math.floor((expMs - nowMs) / 1000));
  if (diffSec <= 0) return "expiring";
  const mins = Math.floor(diffSec / 60);
  const secs = diffSec % 60;
  if (mins > 0) {
    return `${mins}m ${secs.toString().padStart(2, "0")}s left`;
  }
  return `${secs}s left`;
}

export function formatLeaseUsageTime(ts: string): string {
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return ts;
  return d.toISOString().slice(11, 19);
}

export function leasePillText(lease: TrustLease): string {
  if (lease.scope === "confined_test_thread") {
    const cmd = lease.command_key ? ` · ${lease.command_key}` : "";
    return `Tests allowed${cmd} · ${lease.use_count} used`;
  }
  return `Edits allowed · this turn · ${lease.use_count} used`;
}

export function leaseScopeNote(lease: TrustLease): string {
  if (lease.scope === "confined_test_thread") {
    return "Bound to confined runner · exact command only · this turn (30m max)";
  }
  return "Bound to this exclusive worktree · auto-expires when turn ends";
}

export function TrustLeasePopoverContent({
  lease,
  nowMs,
  position,
  popoverRef,
}: {
  lease: TrustLease;
  nowMs: number;
  position?: PopoverPosition | null;
  popoverRef?: React.Ref<HTMLDivElement>;
}) {
  const remaining = formatLeaseRemaining(lease.expires_at, nowMs);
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

  return (
    <div
      ref={popoverRef}
      className="trust-lease-popover"
      role="dialog"
      aria-label="Active trust lease audit"
      data-trust-lease-popover={lease.id}
      style={style}
      onClick={(ev) => ev.stopPropagation()}
    >
      <div className="trust-lease-pop-head">
        <span className="trust-lease-pop-title">
          <span className="trust-lease-glyph" aria-hidden="true">
            ◈
          </span>{" "}
          {lease.scope === "confined_test_thread"
            ? "Confined test lease"
            : "Worktree edit lease"}
        </span>
        {remaining !== "" && (
          <span
            className="trust-lease-ttl mono"
            data-trust-lease-ttl={lease.id}
          >
            {remaining}
          </span>
        )}
      </div>
      <div className="trust-lease-pop-note" data-trust-lease-note>
        {leaseScopeNote(lease)}
      </div>
      <div className="trust-lease-audit" data-trust-lease-audit>
        {lease.usages.length === 0 ? (
          <div className="trust-lease-audit-empty">
            No leased operations used yet
          </div>
        ) : (
          lease.usages.map((u, idx) => (
            <div
              key={`${u.ts}-${idx}`}
              className="trust-lease-audit-row mono"
              data-trust-lease-usage
            >
              <span className="trust-lease-audit-ts">
                {formatLeaseUsageTime(u.ts)}
              </span>
              <span className="trust-lease-audit-sep">·</span>
              <span className="trust-lease-audit-op">
                {u.tool} {u.summary}
              </span>
            </div>
          ))
        )}
      </div>
    </div>
  );
}

export function TrustLeasePillView({
  threadId,
  leases,
  openLeaseId,
  revokingId,
  nowMs,
  compact = false,
  popoverPosition = null,
  portalContainer = null,
  popoverRef,
  onToggle,
  onRevoke,
  onTriggerMount,
}: {
  threadId: string;
  leases: TrustLease[];
  openLeaseId: string | null;
  revokingId: string | null;
  nowMs: number;
  compact?: boolean;
  popoverPosition?: PopoverPosition | null;
  portalContainer?: Element | null;
  popoverRef?: React.Ref<HTMLDivElement>;
  onToggle: (leaseId: string) => void;
  onRevoke: (leaseId: string) => void;
  onTriggerMount?: (leaseId: string, el: HTMLButtonElement | null) => void;
}) {
  const activeLeases = pruneExpiredLeases(leases, nowMs);
  if (activeLeases.length === 0) {
    return null;
  }

  return (
    <>
      {activeLeases.map((lease) => {
        const isOpen = openLeaseId === lease.id;
        const isBusy = revokingId === lease.id;
        const popoverEl = isOpen ? (
          <TrustLeasePopoverContent
            lease={lease}
            nowMs={nowMs}
            position={popoverPosition}
            popoverRef={popoverRef}
          />
        ) : null;
        return (
          <div
            key={lease.id}
            className="trust-lease-wrap"
            data-trust-lease-item={lease.id}
            data-trust-lease-thread={threadId}
          >
            <div
              className={
                "trust-lease-pill" +
                (isOpen ? " is-open" : "") +
                (compact ? " is-compact" : "")
              }
              data-trust-lease-pill={lease.id}
            >
              <button
                ref={(el) => onTriggerMount?.(lease.id, el)}
                type="button"
                className="trust-lease-trigger"
                data-trust-lease-toggle={lease.id}
                aria-expanded={isOpen}
                aria-haspopup="dialog"
                title={leaseScopeNote(lease)}
                onClick={(ev) => {
                  ev.stopPropagation();
                  onToggle(lease.id);
                }}
              >
                <span className="trust-lease-glyph" aria-hidden="true">
                  ◈
                </span>
                <span className="trust-lease-label">{leasePillText(lease)}</span>
              </button>
              <button
                type="button"
                className="trust-lease-revoke"
                data-trust-lease-revoke={lease.id}
                aria-label="Revoke trust lease"
                title="Revoke lease immediately — subsequent edits will require approval"
                disabled={isBusy}
                onClick={(ev) => {
                  ev.stopPropagation();
                  onRevoke(lease.id);
                }}
              >
                ×
              </button>
            </div>
            {popoverEl !== null &&
              (portalContainer !== null
                ? createPortal(popoverEl, portalContainer)
                : popoverEl)}
          </div>
        );
      })}
    </>
  );
}

export function TrustLeasePill({
  threadId,
  leases,
  onRevoke,
  compact = false,
  initialOpenLeaseId = null,
}: {
  threadId: string;
  leases: TrustLease[];
  onRevoke: (threadId: string, leaseId: string) => Promise<void> | void;
  compact?: boolean;
  initialOpenLeaseId?: string | null;
}) {
  const [openLeaseId, setOpenLeaseId] = useState<string | null>(
    initialOpenLeaseId,
  );
  const [revokingId, setRevokingId] = useState<string | null>(null);
  const [nowMs, setNowMs] = useState<number>(() => Date.now());
  const [popoverPos, setPopoverPos] = useState<PopoverPosition | null>(null);
  const wrapRef = useRef<HTMLDivElement | null>(null);
  const popoverRef = useRef<HTMLDivElement | null>(null);
  const triggerRefs = useRef<Record<string, HTMLButtonElement | null>>({});

  useEffect(() => {
    setOpenLeaseId(initialOpenLeaseId);
  }, [threadId, initialOpenLeaseId]);

  const activeLeases = useMemo(
    () => pruneExpiredLeases(leases, nowMs),
    [leases, nowMs],
  );

  // Schedule automatic reconciliation at the earliest lease's expires_at so
  // the pill disappears cleanly at TTL expiry instead of sticking on "expiring".
  useEffect(() => {
    if (activeLeases.length === 0 || typeof window === "undefined") return;
    let earliestMs: number | null = null;
    for (const l of activeLeases) {
      const exp = Date.parse(l.expires_at);
      if (!Number.isNaN(exp) && (earliestMs === null || exp < earliestMs)) {
        earliestMs = exp;
      }
    }
    if (earliestMs === null) return;
    const delay = Math.max(0, earliestMs - Date.now()) + 25;
    const timer = window.setTimeout(() => {
      setNowMs(Date.now());
    }, delay);
    return () => window.clearTimeout(timer);
  }, [activeLeases]);

  const updatePopoverPosition = useCallback(() => {
    if (openLeaseId === null || typeof window === "undefined") {
      setPopoverPos(null);
      return;
    }
    const triggerEl = triggerRefs.current[openLeaseId];
    if (!triggerEl) return;
    const rect = triggerEl.getBoundingClientRect();
    const popRect = popoverRef.current?.getBoundingClientRect();
    setPopoverPos(
      computePopoverPosition(
        rect,
        { width: window.innerWidth, height: window.innerHeight },
        popRect
          ? { width: popRect.width || undefined, height: popRect.height || undefined }
          : undefined,
      ),
    );
  }, [openLeaseId]);

  useLayoutEffect(() => {
    updatePopoverPosition();
  }, [updatePopoverPosition, activeLeases.length]);

  useEffect(() => {
    if (openLeaseId === null) return;
    setNowMs(Date.now());
    updatePopoverPosition();
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    const onDocDown = (ev: MouseEvent): void => {
      const target = ev.target as Node;
      const inWrap = wrapRef.current?.contains(target) ?? false;
      const inPopover = popoverRef.current?.contains(target) ?? false;
      if (!inWrap && !inPopover) {
        setOpenLeaseId(null);
      }
    };
    const onKeyDown = (ev: KeyboardEvent): void => {
      if (ev.key === "Escape") {
        setOpenLeaseId(null);
      }
    };
    const onViewportChange = (): void => updatePopoverPosition();
    document.addEventListener("mousedown", onDocDown);
    document.addEventListener("keydown", onKeyDown);
    window.addEventListener("resize", onViewportChange);
    window.addEventListener("scroll", onViewportChange, true);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("mousedown", onDocDown);
      document.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("resize", onViewportChange);
      window.removeEventListener("scroll", onViewportChange, true);
    };
  }, [openLeaseId, updatePopoverPosition]);

  if (activeLeases.length === 0) {
    return null;
  }

  const portalContainer =
    typeof document !== "undefined" ? document.body : null;

  return (
    <div
      className={"trust-lease-group" + (compact ? " is-compact" : "")}
      ref={wrapRef}
      data-trust-lease-group={threadId}
    >
      <TrustLeasePillView
        threadId={threadId}
        leases={activeLeases}
        openLeaseId={openLeaseId}
        revokingId={revokingId}
        nowMs={nowMs}
        compact={compact}
        popoverPosition={popoverPos}
        portalContainer={portalContainer}
        popoverRef={popoverRef}
        onTriggerMount={(leaseId, el) => {
          triggerRefs.current[leaseId] = el;
        }}
        onToggle={(leaseId) =>
          setOpenLeaseId((cur) => (cur === leaseId ? null : leaseId))
        }
        onRevoke={(leaseId) => {
          setRevokingId(leaseId);
          void Promise.resolve(onRevoke(threadId, leaseId)).finally(() => {
            setRevokingId((cur) => (cur === leaseId ? null : cur));
            setOpenLeaseId((cur) => (cur === leaseId ? null : cur));
          });
        }}
      />
    </div>
  );
}
