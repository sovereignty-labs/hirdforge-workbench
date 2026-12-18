import {
  useCallback,
  useEffect,
  useRef,
  type DependencyList,
  type RefObject,
} from "react";

export const STICK_TO_BOTTOM_THRESHOLD_PX = 80;

/**
 * True when a scroll container's viewport is within `threshold` px of its
 * bottom edge.
 */
export function isScrolledNearBottom(
  el: Pick<HTMLElement, "scrollHeight" | "scrollTop" | "clientHeight">,
  threshold = STICK_TO_BOTTOM_THRESHOLD_PX,
): boolean {
  return el.scrollHeight - el.scrollTop - el.clientHeight <= threshold;
}

/**
 * Stick-to-bottom autoscroll controller for growing chat/transcript panes.
 * Scrolls synchronously and once in requestAnimationFrame so post-commit
 * markdown or flex height expansion still lands at the bottom, while leaving
 * upward-scrolled viewports untouched until re-pinned.
 */
export function useStickToBottom<T extends HTMLElement>(
  active: boolean,
  deps: DependencyList,
  resetDeps: DependencyList = [],
): {
  scrollRef: RefObject<T | null>;
  pinnedRef: RefObject<boolean>;
  onScroll: () => void;
  pinToBottom: () => void;
} {
  const scrollRef = useRef<T | null>(null);
  const pinnedRef = useRef(true);
  const rafIdRef = useRef<number | null>(null);

  const cancelPendingRaf = useCallback(() => {
    if (
      rafIdRef.current !== null &&
      typeof cancelAnimationFrame === "function"
    ) {
      cancelAnimationFrame(rafIdRef.current);
    }
    rafIdRef.current = null;
  }, []);

  const onScroll = useCallback(() => {
    const el = scrollRef.current;
    if (!el) return;
    pinnedRef.current = isScrolledNearBottom(el);
  }, []);

  const scrollToBottom = useCallback((): void => {
    const el = scrollRef.current;
    if (!el || !pinnedRef.current) return;
    el.scrollTop = el.scrollHeight;
    if (typeof requestAnimationFrame !== "function") return;
    cancelPendingRaf();
    rafIdRef.current = requestAnimationFrame(() => {
      rafIdRef.current = null;
      const current = scrollRef.current;
      if (current && pinnedRef.current) {
        current.scrollTop = current.scrollHeight;
      }
    });
  }, [cancelPendingRaf]);

  const pinToBottom = useCallback(() => {
    pinnedRef.current = true;
    scrollToBottom();
  }, [scrollToBottom]);

  // Registered before the scroll effect so switching targets or re-entering
  // the view re-pins before the commit's scroll check runs.
  useEffect(() => {
    if (active) {
      pinnedRef.current = true;
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, ...resetDeps]);

  useEffect(() => {
    if (!active) return;
    scrollToBottom();
    return cancelPendingRaf;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, scrollToBottom, cancelPendingRaf, ...deps]);

  useEffect(() => cancelPendingRaf, [cancelPendingRaf]);

  return { scrollRef, pinnedRef, onScroll, pinToBottom };
}
