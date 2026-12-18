// Small shared pieces: the copy button and the icon set. Icons are inline
// SVG on a 16-unit grid, stroked in currentColor, so they take the text
// colour of wherever they sit.
import { useEffect, useRef, useState, type ReactNode } from "react";
import { writeClipboard } from "./clipboard";

export function CopyButton({
  text,
  label = "copy",
  className = "",
}: {
  text: string | (() => string);
  label?: string;
  className?: string;
}) {
  const [done, setDone] = useState(false);
  const timer = useRef<number | null>(null);
  useEffect(
    () => () => {
      if (timer.current !== null) window.clearTimeout(timer.current);
    },
    [],
  );
  return (
    <button
      type="button"
      className={"copy-btn " + className}
      aria-label={label}
      title={done ? "copied" : label}
      data-copied={done ? "true" : "false"}
      onClick={(ev) => {
        ev.stopPropagation();
        void writeClipboard(typeof text === "function" ? text() : text).then(() => {
          setDone(true);
          if (timer.current !== null) window.clearTimeout(timer.current);
          timer.current = window.setTimeout(() => setDone(false), 1400);
        });
      }}
    >
      {done ? <CheckIcon /> : <CopyIcon />}
    </button>
  );
}

function Svg({ children, size = 14 }: { children: ReactNode; size?: number }) {
  return (
    <svg
      viewBox="0 0 16 16"
      width={size}
      height={size}
      fill="none"
      stroke="currentColor"
      strokeWidth="1.3"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      {children}
    </svg>
  );
}

export const CopyIcon = () => (
  <Svg>
    <rect x="5.5" y="5.5" width="8" height="8" rx="1.6" />
    <path d="M10.5 5.5V3.8c0-.9-.7-1.6-1.6-1.6H3.8c-.9 0-1.6.7-1.6 1.6v5.1c0 .9.7 1.6 1.6 1.6h1.7" />
  </Svg>
);

export const CheckIcon = () => (
  <Svg>
    <path d="m3.2 8.4 3 3 6.6-6.8" />
  </Svg>
);

export const ChevronIcon = () => (
  <Svg size={12}>
    <path d="m6 3.5 4.5 4.5L6 12.5" />
  </Svg>
);

export const PlusIcon = () => (
  <Svg>
    <path d="M8 3v10M3 8h10" />
  </Svg>
);

export const BranchIcon = () => (
  <Svg>
    <circle cx="4.5" cy="3.5" r="1.4" />
    <circle cx="4.5" cy="12.5" r="1.4" />
    <circle cx="11.5" cy="5.5" r="1.4" />
    <path d="M4.5 4.9v6.2M11.5 6.9c0 2.6-3.2 2.4-6.4 4.2" />
  </Svg>
);

export const PaperclipIcon = () => (
  <Svg size={15}>
    <path d="m13 7.6-5.2 5.2a3.1 3.1 0 0 1-4.4-4.4l5.6-5.6a2 2 0 0 1 2.9 2.9l-5.5 5.5a.9.9 0 0 1-1.3-1.3l5-5" />
  </Svg>
);

export const ArrowUpIcon = () => (
  <Svg size={15}>
    <path d="M8 13V3.4M3.8 7.4 8 3.2l4.2 4.2" />
  </Svg>
);

export const StopIcon = () => (
  <svg viewBox="0 0 16 16" width="12" height="12" aria-hidden="true">
    <rect x="3.5" y="3.5" width="9" height="9" rx="1.6" fill="currentColor" />
  </svg>
);

export const ArrowDownIcon = () => (
  <Svg>
    <path d="M8 3v9.6M3.8 8.6 8 12.8l4.2-4.2" />
  </Svg>
);

export const TrashIcon = () => (
  <Svg>
    <path d="M2.8 4.2h10.4M6.2 4.2V2.8h3.6v1.4M4 4.2l.7 9h6.6l.7-9M6.7 6.6v4.4M9.3 6.6v4.4" />
  </Svg>
);

export const MenuIcon = () => (
  <Svg size={16}>
    <path d="M2.5 4.5h11M2.5 8h11M2.5 11.5h11" />
  </Svg>
);

export const CloseIcon = () => (
  <Svg>
    <path d="m4 4 8 8M12 4l-8 8" />
  </Svg>
);

export const SearchIcon = () => (
  <Svg>
    <circle cx="7" cy="7" r="4.2" />
    <path d="m10.2 10.2 3.3 3.3" />
  </Svg>
);

export const BackIcon = () => (
  <Svg>
    <path d="M13 8H3.4M7.4 3.8 3.2 8l4.2 4.2" />
  </Svg>
);

export const RefreshIcon = () => (
  <Svg>
    <path d="M13 8a5 5 0 1 1-1.6-3.7M13 2.8v2.6h-2.6" />
  </Svg>
);

export const FolderIcon = () => (
  <Svg>
    <path d="M1.8 4.2c0-.6.5-1 1-1h3.1l1.4 1.5h5.9c.6 0 1 .4 1 1v6.3c0 .6-.4 1-1 1H2.8c-.5 0-1-.4-1-1z" />
  </Svg>
);

// One duration format for the transcript: ms under a second, then seconds
// with one decimal, then m:ss.
export function formatDuration(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return "";
  if (ms < 1000) return `${Math.round(ms)}ms`;
  const s = ms / 1000;
  if (s < 60) return `${s.toFixed(s < 10 ? 1 : 0)}s`;
  const m = Math.floor(s / 60);
  const rem = Math.floor(s % 60);
  return `${m}m ${String(rem).padStart(2, "0")}s`;
}

// A clock that re-renders its owner once a second while active.
export function useNow(active: boolean): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!active) return;
    setNow(Date.now());
    const id = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [active]);
  return now;
}

// A running clock: whole seconds, then m:ss.
export function formatElapsed(ms: number): string {
  const s = Math.floor(Math.max(0, ms) / 1000);
  if (s < 60) return `${s}s`;
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}
