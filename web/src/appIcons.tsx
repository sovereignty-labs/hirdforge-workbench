export function ActivityIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <rect
        x="2.2"
        y="2.6"
        width="11.6"
        height="10.8"
        rx="1.2"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.2"
      />
      <path d="M10 2.6v10.8" stroke="currentColor" strokeWidth="1.2" />
    </svg>
  );
}

/** Crisp 1.5px monochrome play triangle — Stage tile "Run now". */
export function PlayTriangleIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <path
        d="M5.2 3.8v8.4l7-4.2z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/** Pause bars — Stage tile pause toggle. */
export function PauseBarsIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <path
        d="M5.6 3.6v8.8M10.4 3.6v8.8"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}

/** Outlined play (paused state) — Stage tile wake toggle. */
export function PlayOutlineIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <circle
        cx="8"
        cy="8"
        r="5.4"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
      />
      <path
        d="M6.8 5.6v4.8l3.6-2.4z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/** Sliders glyph — Stage tile "open detail". */
export function SlidersIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <path
        d="M2.6 4.4h10.8M2.6 8h10.8M2.6 11.6h10.8"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
      <circle cx="6.2" cy="4.4" r="1.5" fill="currentColor" />
      <circle cx="9.8" cy="8" r="1.5" fill="currentColor" />
      <circle cx="5" cy="11.6" r="1.5" fill="currentColor" />
    </svg>
  );
}

/** Diagonal expand arrows — Stage tile zoom toggle. */
export function ExpandArrowsIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <path
        d="M6.6 2.8H2.8v3.8M9.4 13.2h3.8V9.4"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
      <path d="M6.6 2.8 2.8 6.6M13.2 13.2 9.4 9.4" fill="none" stroke="currentColor" strokeWidth="1.5" />
    </svg>
  );
}

/** Close cross — tile remove. */
export function CloseXIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <path
        d="M4.4 4.4l7.2 7.2M11.6 4.4l-7.2 7.2"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}

export function ArchiveIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <path
        d="M2.2 3.2h11.6v2.1H2.2z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.2"
      />
      <path
        d="M3.3 5.3h9.4v7.3H3.3z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.2"
      />
      <path d="M6.2 8.2h3.6" stroke="currentColor" strokeWidth="1.2" />
    </svg>
  );
}

export function RestoreIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <path
        d="M8 3.1v5.2M5.7 5.4 8 3.1l2.3 2.3"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.2"
      />
      <path
        d="M3.2 9.4h9.6v3.4H3.2z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.2"
      />
    </svg>
  );
}

export function FolderPlusIcon() {
  return (
    <svg viewBox="0 0 16 16" width="14" height="14" aria-hidden="true">
      <path
        d="M1.5 4.2h4l1.2 1.4h7.8v7.2h-13z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.2"
      />
      <path d="M10.5 8.6v3.2M8.9 10.2h3.2" stroke="currentColor" strokeWidth="1.2" />
    </svg>
  );
}

// --- Voice / lane icon set (PR C redesign) ---------------------------------
// Crisp monochrome 1.5px-stroke inline SVGs — the house idiom, zero emoji.

/** A quiet CPU die: the fleet lane header mark. */
export function CpuIcon({ size = 13 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <rect
        x="4.2"
        y="4.2"
        width="7.6"
        height="7.6"
        rx="1.2"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
      />
      <rect
        x="6.6"
        y="6.6"
        width="2.8"
        height="2.8"
        rx="0.5"
        fill="currentColor"
        opacity="0.85"
      />
      <path
        d="M6.2 1.6v2.6M9.8 1.6v2.6M6.2 11.8v2.6M9.8 11.8v2.6M1.6 6.2h2.6M1.6 9.8h2.6M11.8 6.2h2.6M11.8 9.8h2.6"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}

/** Sleek minimal microphone. */
export function MicIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <rect
        x="6"
        y="1.8"
        width="4"
        height="8"
        rx="2"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
      />
      <path
        d="M3.4 7.6v1.2a4.6 4.6 0 0 0 9.2 0V7.6M8 13.4v1"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}

/** Crisp stop square. */
export function StopSquareIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <rect
        x="3.6"
        y="3.6"
        width="8.8"
        height="8.8"
        rx="1.4"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
      />
    </svg>
  );
}

/** Refined handset with a signal arc — the hands-free call. */
export function PhoneCallIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <path
        d="M2.2 4.4c0-1 .8-1.8 1.8-1.8h1.1c.4 0 .8.3.9.7l.6 2.4c.1.4-.1.8-.4 1l-1 .7a9.4 9.4 0 0 0 3.4 3.4l.7-1c.2-.3.6-.5 1-.4l2.4.6c.4.1.7.5.7.9v1.1c0 1-.8 1.8-1.8 1.8A10.4 10.4 0 0 1 2.2 4.4Z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinejoin="round"
      />
      <path
        d="M9.6 2.6a5 5 0 0 1 3.8 3.8M9.2 5.4a2.6 2.6 0 0 1 1.6 1.6"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}

/** Speaker with a sound wave — auto-speak on / audition. */
export function SpeakerWaveIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <path
        d="M2.4 6.2h2.2L8 3.4v9.2L4.6 9.8H2.4z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinejoin="round"
      />
      <path
        d="M10.4 6a3 3 0 0 1 0 4M12.4 4.4a5.4 5.4 0 0 1 0 7.2"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}

/** Speaker with a slash — muted / auto-speak off. */
export function SpeakerOffIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <path
        d="M2.4 6.2h2.2L8 3.4v9.2L4.6 9.8H2.4z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinejoin="round"
      />
      <path
        d="m10.6 6.4 3.2 3.2m0-3.2-3.2 3.2"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}

/** Concise summary lines — plain-language spoken summary toggle. */
export function SummaryLinesIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <path
        d="M2.6 4.4h10.8M2.6 8h9.2M2.6 11.6h6.4"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}

// --- Wave 2A (P1-9 / P2): command-bar glyphs and icon craft ------------------
export { BranchIcon } from "./ui";
import { BranchIcon } from "./ui";

/** Crisp 8-tooth mechanical gear: an outlined ring body, a hollow hub, and
 *  even radial teeth. Every tooth sits at a 45° step so the glyph reads cleanly
 *  at 14px, and the two concentric circles keep the silhouette unambiguous. */
export function GearIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <g
        fill="none"
        stroke="currentColor"
        strokeWidth="1.4"
        strokeLinecap="round"
        strokeLinejoin="round"
      >
        {/* ring body + hollow hub */}
        <circle cx="8" cy="8" r="4.6" />
        <circle cx="8" cy="8" r="1.7" />
        {/* eight teeth, one per 45° step (N, NE, E, …) */}
        <path d="M13 8h1.6M11.54 11.54l1.13 1.13M8 13v1.6M4.46 11.54l-1.13 1.13M3 8H1.4M4.46 4.46 3.33 3.33M8 3V1.4M11.54 4.46l1.13-1.13" />
      </g>
    </svg>
  );
}

/** Rail dock swap glyph: a panel with the rail side shaded (left/right). */
export function DockIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <rect
        x="2"
        y="3"
        width="12"
        height="10"
        rx="1.6"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.3"
      />
      <path d="M10.6 3.2v9.6" stroke="currentColor" strokeWidth="1.3" />
      <path
        d="M5.2 6.6 3.8 8l1.4 1.4M6.8 6.6 8.2 8 6.8 9.4"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.3"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/** Activity sidebar glyph: a pane with a pulse line (inspector). */
export function ActivitySidebarIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <rect
        x="2.2"
        y="2.6"
        width="11.6"
        height="10.8"
        rx="1.2"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.3"
      />
      <path
        d="M4 9.2h2l1.2-2.8 1.6 4.4 1.2-2.4H12"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.3"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/** Speech bubble — the Chat mode verb. */
export function ChatBubbleIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <path
        d="M2.6 4.2a1.6 1.6 0 0 1 1.6-1.6h7.6a1.6 1.6 0 0 1 1.6 1.6v5.2a1.6 1.6 0 0 1-1.6 1.6H7.4L4.6 13.6v-2.6h-.4a1.6 1.6 0 0 1-1.6-1.6z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.3"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/** A standing Tomte: a small star-mark agent. */
export function TomteIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <path
        d="M8 1.8 9.6 6l4.2 1.6L9.6 9.2 8 13.4 6.4 9.2 2.2 7.6 6.4 6z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.3"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/** Crescent moon — the theme verb. */
export function MoonIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <path
        d="M13.4 9.6A5.8 5.8 0 0 1 6.4 2.6a5.8 5.8 0 1 0 7 7z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.3"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/** Plus in a circle — the new-thing verbs. */
export function PlusCircleIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <circle cx="8" cy="8" r="5.6" fill="none" stroke="currentColor" strokeWidth="1.3" />
      <path d="M8 5.4v5.2M5.4 8h5.2" stroke="currentColor" strokeWidth="1.3" strokeLinecap="round" />
    </svg>
  );
}

/** Spark — generic action mark. */
export function SparkIcon({ size = 14 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <path
        d="M8 2.4 9.3 6.7 13.6 8 9.3 9.3 8 13.6 6.7 9.3 2.4 8 6.7 6.7z"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.3"
        strokeLinejoin="round"
      />
    </svg>
  );
}

/** Three horizontal dots — compact More menu trigger on phones. */
export function EllipsisIcon({ size = 15 }: { size?: number }) {
  return (
    <svg viewBox="0 0 16 16" width={size} height={size} aria-hidden="true">
      <circle cx="3.5" cy="8" r="1.3" fill="currentColor" />
      <circle cx="8" cy="8" r="1.3" fill="currentColor" />
      <circle cx="12.5" cy="8" r="1.3" fill="currentColor" />
    </svg>
  );
}

/** The glyph for one command-bar verb (pure map; falls back to a spark). */
export function PaletteActionIcon({ actionId, size = 14 }: { actionId: string; size?: number }) {
  switch (actionId) {
    case "mode-projects":
      return <DockIcon size={size} />;
    case "mode-chat":
      return <ChatBubbleIcon size={size} />;
    case "mode-design":
      return <SparkIcon size={size} />;
    case "mode-tomte":
      return <TomteIcon size={size} />;
    case "new-thread":
    case "new-chat":
    case "new-tomte":
      return <PlusCircleIcon size={size} />;
    case "toggle-theme":
      return <MoonIcon size={size} />;
    case "open-settings":
      return <GearIcon size={size} />;
    case "open-git":
      return <BranchIcon />;
    case "open-prs":
      return <ActivitySidebarIcon size={size} />;
    default:
      return <SparkIcon size={size} />;
  }
}
