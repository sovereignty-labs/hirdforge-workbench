import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type RefObject,
} from "react";
import {
  api,
  type PreviewStatusResponse,
  type PreviewTabSummary,
  type Project,
  type Thread,
  type VisualArtifact,
} from "./api";
import { projectDisplayName, threadDisplayTitle } from "./appShared";
import { PreviewPanel } from "./PreviewPanel";
import { subscribePreferences } from "./preferences";
import { ComposerShell, composerSendHint, shouldSubmitOnKeyDown } from "./ComposerShell";
import { resolveEnterAction } from "./sendMode";
import { effectiveTheme } from "./theme";
import "./design.css";
import {
  ArrowUpIcon,
  BackIcon,
  BranchIcon,
  CloseIcon,
  FolderIcon,
  MenuIcon,
  PlusIcon,
  StopIcon,
} from "./ui";

export const MAX_PINS_PER_ARTIFACT = 50;

export interface DesignPin {
  id: number;
  selector: string;
  tag: string;
  text: string;
  xPct: number;
  yPct: number;
  vxPct: number;
  vyPct: number;
  rect: { x: number; y: number; width: number; height: number };
  note: string;
}

function sanitizeInline(raw: string): string {
  return raw
    .replace(/[\r\n]+/g, " ")
    .replace(/`/g, "'")
    .trim();
}

export function formatPinsForComposer(
  artifactTitle: string,
  pins: DesignPin[],
): string {
  if (pins.length === 0) return "";
  const title = sanitizeInline(artifactTitle) || "Design Mockup";
  const lines: string[] = [`### Visual Feedback: ${title}`, ""];
  for (const pin of pins) {
    const target =
      sanitizeInline(pin.selector) || sanitizeInline(pin.tag) || "element";
    const x = Number.isFinite(pin.xPct) ? Number(pin.xPct.toFixed(2)) : 0;
    const y = Number.isFinite(pin.yPct) ? Number(pin.yPct.toFixed(2)) : 0;
    lines.push(`- [#${pin.id}] \`${target}\` (${x}%, ${y}%)`);
    const excerpt = sanitizeInline(pin.text).replace(/"/g, "'");
    if (excerpt) {
      lines.push(`  > Element text (untrusted): "${excerpt}"`);
    }
    const note = pin.note.replace(/\r\n?/g, "\n").trim();
    lines.push(
      note
        ? `  - Feedback: ${note}`
        : `  - Feedback: (pinned for visual review)`,
    );
  }
  return lines.join("\n");
}

interface ArtifactRevision {
  artifact: VisualArtifact;
  revNumber: number;
  stackKey: string;
  stackTitle: string;
}

interface ArtifactStack {
  key: string;
  title: string;
  revisions: ArtifactRevision[];
  latest: ArtifactRevision;
}

function compareArtifactsAsc(a: VisualArtifact, b: VisualArtifact): number {
  const ca = a.created_at || "";
  const cb = b.created_at || "";
  if (ca !== cb) return ca < cb ? -1 : 1;
  if (a.id !== b.id) return a.id < b.id ? -1 : 1;
  return 0;
}

function buildArtifactStacks(artifacts: VisualArtifact[]): {
  stacks: ArtifactStack[];
  byId: Map<string, ArtifactRevision>;
  orderedNewestFirst: ArtifactRevision[];
} {
  const sortedAsc = [...artifacts].sort(compareArtifactsAsc);
  const grouped = new Map<string, VisualArtifact[]>();

  for (const art of sortedAsc) {
    const norm = art.title.trim().toLowerCase() || "untitled";
    const list = grouped.get(norm);
    if (list) {
      list.push(art);
    } else {
      grouped.set(norm, [art]);
    }
  }

  const byId = new Map<string, ArtifactRevision>();
  const stacks: ArtifactStack[] = [];

  for (const [key, list] of grouped.entries()) {
    const stackTitle = list[list.length - 1]?.title.trim() || "Untitled mockup";
    const revisions: ArtifactRevision[] = list.map((artifact, idx) => {
      const rev: ArtifactRevision = {
        artifact,
        revNumber: idx + 1,
        stackKey: key,
        stackTitle,
      };
      byId.set(artifact.id, rev);
      return rev;
    });
    stacks.push({
      key,
      title: stackTitle,
      revisions,
      latest: revisions[revisions.length - 1],
    });
  }

  stacks.sort((a, b) => -compareArtifactsAsc(a.latest.artifact, b.latest.artifact));

  const orderedNewestFirst = [...sortedAsc]
    .reverse()
    .map((a) => byId.get(a.id)!)
    .filter(Boolean);

  return { stacks, byId, orderedNewestFirst };
}

function tabDisplayLabel(tab: PreviewTabSummary): { title: string; host: string } {
  let host = "";
  try {
    const u = new URL(tab.url);
    host = u.host || tab.url;
  } catch {
    host = tab.url === "about:blank" ? "about:blank" : tab.url;
  }
  const title = tab.title?.trim() || host || "New tab";
  return { title, host };
}

function clampPct(value: unknown): number {
  const n = typeof value === "number" ? value : Number(value);
  if (!Number.isFinite(n)) return 0;
  return Math.round(Math.max(0, Math.min(100, n)) * 100) / 100;
}

function safeInt(value: unknown, minValue = -100000): number {
  const n = typeof value === "number" ? value : Number(value);
  if (!Number.isFinite(n)) return 0;
  return Math.max(minValue, Math.round(n));
}

const VIEWPORT_PRESETS = [
  { id: "fit", label: "Fit", width: null as number | null },
  { id: "desktop", label: "Desktop 1440", width: 1440 },
  { id: "laptop", label: "Laptop 1280", width: 1280 },
  { id: "tablet", label: "Tablet 768", width: 768 },
  { id: "mobile", label: "Mobile 390", width: 390 },
] as const;

type ViewportPresetId = (typeof VIEWPORT_PRESETS)[number]["id"];

const STARTER_PROMPTS = [
  {
    label: "Workspace Dashboard",
    hint: "Generate an interactive dashboard mockup.",
    prompt:
      "Generate an interactive multi-pane engineering dashboard mockup with live status cards, a dense data table, and an action toolbar, styled to match the Workbench look and feel.",
  },
  {
    label: "Onboarding / Flow",
    hint: "Explore a multi-step wizard or modal layout visually.",
    prompt:
      "Generate a mockup of a 3-step setup flow with validation states, keyboard hints, and clear primary and secondary actions.",
  },
  {
    label: "Component States",
    hint: "Compare default, hover, held, and error states side by side.",
    prompt:
      "Generate a component specimen board showing card, pill, toolbar, and inline form states across idle, working, held, and error looks.",
  },
] as const;

// QA #05 (P2): explicit light/dark base styling injected into every sandboxed
// artifact preview so the chosen preview theme always wins — artifacts whose
// own `@media (prefers-color-scheme: dark)` rules disagree with the host
// browser can no longer leave unreadable low-contrast text underneath the
// Workbench light override.
export const PREVIEW_THEME_OVERRIDE_CSS = `
html[data-workbench-preview-theme="light"] {
  color-scheme: light only;
  --ground: #f4f4f6;
  --surface: #ffffff;
  --surface-2: #ecedef;
  --line: #d5d5dc;
  --line-soft: #e3e3e9;
  --text: #17171c;
  --text-2: #4a4a55;
  --text-3: #74747f;
  --accent: #3468c8;
  --warn: #b57d1c;
  --crit: #c03434;
  --good: #2f8a4c;
}
html[data-workbench-preview-theme="dark"] {
  color-scheme: dark only;
  --ground: #101014;
  --surface: #191a20;
  --surface-2: #212229;
  --line: #32333d;
  --line-soft: #282930;
  --text: #ececf2;
  --text-2: #b4b5c2;
  --text-3: #848590;
  --accent: #7aa2ff;
  --warn: #f2b64b;
  --crit: #ff7a7a;
  --good: #62c98a;
}
`;

function rewriteMediaColorSchemeChunk(
  css: string,
  theme: "dark" | "light",
): string {
  // Handle negated `not (prefers-color-scheme: X)` first so it isn't left
  // with a double `not not all` when X matches the disabled scheme.
  let out = css.replace(
    /\bnot\s+\(\s*prefers-color-scheme\s*:\s*(light|dark)\s*\)/gi,
    (_m, scheme: string) =>
      scheme.toLowerCase() === theme ? "not all" : "all",
  );
  // Handle `... and (prefers-color-scheme: X)` and `(prefers-color-scheme: X) and ...`
  // so compound media queries stay syntactically valid without extra spaces.
  out = out.replace(
    /\s+\band\s*\(\s*prefers-color-scheme\s*:\s*(light|dark)\s*\)/gi,
    (_m, scheme: string) =>
      scheme.toLowerCase() === theme
        ? ""
        : " and (max-width: 0px) and (min-width: 1px)",
  );
  out = out.replace(
    /\(\s*prefers-color-scheme\s*:\s*(light|dark)\s*\)\s*and(?:\s+|(?=\())/gi,
    (_m, scheme: string) =>
      scheme.toLowerCase() === theme
        ? ""
        : "(max-width: 0px) and (min-width: 1px) and ",
  );
  // Standalone `(prefers-color-scheme: X)`: force matching scheme to `all` and
  // the opposite scheme to `not all`, preserving a space after `@media` in
  // minified CSS such as `@media(prefers-color-scheme:dark)`.
  out = out.replace(
    /(@media\b)?\(\s*prefers-color-scheme\s*:\s*(light|dark)\s*\)/gi,
    (
      _m,
      atMedia: string | undefined,
      scheme: string,
      offset: number,
      full: string,
    ) => {
      const rep = scheme.toLowerCase() === theme ? "all" : "not all";
      if (atMedia) return `${atMedia} ${rep}`;
      const prev = offset > 0 ? full[offset - 1] : "";
      return /[a-zA-Z0-9_-]/.test(prev) ? ` ${rep}` : rep;
    },
  );
  return out;
}

function rewriteMediaColorScheme(
  css: string,
  theme: "dark" | "light",
): string {
  // Walk CSS while skipping /* ... */ comments and '...' / "..." strings so
  // string literals or comment documentation are never rewritten.
  const parts: string[] = [];
  let codeStart = 0;
  let i = 0;
  while (i < css.length) {
    if (css.startsWith("/*", i)) {
      if (i > codeStart) {
        parts.push(rewriteMediaColorSchemeChunk(css.slice(codeStart, i), theme));
      }
      const end = css.indexOf("*/", i + 2);
      const commentEnd = end === -1 ? css.length : end + 2;
      parts.push(css.slice(i, commentEnd));
      i = commentEnd;
      codeStart = i;
      continue;
    }
    const ch = css[i];
    if (ch === '"' || ch === "'") {
      if (i > codeStart) {
        parts.push(rewriteMediaColorSchemeChunk(css.slice(codeStart, i), theme));
      }
      const quote = ch;
      let j = i + 1;
      while (j < css.length) {
        if (css[j] === "\\") {
          j += 2;
          continue;
        }
        if (css[j] === quote) {
          j += 1;
          break;
        }
        j += 1;
      }
      parts.push(css.slice(i, j));
      i = j;
      codeStart = i;
      continue;
    }
    i += 1;
  }
  if (codeStart < css.length) {
    parts.push(rewriteMediaColorSchemeChunk(css.slice(codeStart), theme));
  }
  return parts.join("");
}

function upsertHtmlTagAttributes(
  openTag: string,
  theme: "dark" | "light",
): string {
  const selfClosing = openTag.endsWith("/>");
  let inner = openTag.slice(0, selfClosing ? -2 : -1);

  const setOrUpdateAttr = (name: string, value: string, onlyIfPresent = false) => {
    const attrRe = new RegExp(
      `(^|\\s)${name}\\s*=\\s*(?:"[^"]*"|'[^']*'|[^\\s>]+)`,
      "i",
    );
    if (attrRe.test(inner)) {
      inner = inner.replace(attrRe, `$1${name}="${value}"`);
    } else if (!onlyIfPresent) {
      inner += ` ${name}="${value}"`;
    }
  };

  setOrUpdateAttr("data-workbench-preview-theme", theme);
  // If the server-prepared artifact already carries `data-theme`, keep it in
  // sync with the forced preview theme on first paint (before postMessage).
  setOrUpdateAttr("data-theme", theme, true);

  const styleRe = /(^|\s)style\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))/i;
  const styleMatch = inner.match(styleRe);
  if (styleMatch) {
    const existing = (styleMatch[2] ?? styleMatch[3] ?? styleMatch[4] ?? "").trim();
    const cleaned = existing
      .replace(/(?:^|;)\s*color-scheme\s*:[^;]*/gi, "")
      .replace(/^[\s;]+|[\s;]+$/g, "");
    const nextStyle = cleaned
      ? `${cleaned}; color-scheme: ${theme}`
      : `color-scheme: ${theme}`;
    const quote = styleMatch[3] !== undefined ? "'" : '"';
    const escapedStyle =
      quote === "'"
        ? nextStyle.replace(/'/g, "&#39;")
        : nextStyle.replace(/"/g, "&quot;");
    inner = inner.replace(
      styleRe,
      () => `${styleMatch[1]}style=${quote}${escapedStyle}${quote}`,
    );
  } else {
    inner += ` style="color-scheme: ${theme}"`;
  }

  return `${inner}${selfClosing ? "/>" : ">"}`;
}

function findTagEnd(html: string, from: number): number {
  let quote: string | null = null;
  for (let i = from; i < html.length; i += 1) {
    const ch = html[i];
    if (quote) {
      if (ch === quote) quote = null;
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
    } else if (ch === ">") {
      return i;
    }
  }
  return -1;
}

function findClosingRawTag(
  html: string,
  from: number,
  tagName: string,
): { start: number; end: number } | null {
  const re = new RegExp(`</${tagName}(?:\\s[^>]*)?>`, "ig");
  re.lastIndex = from;
  const m = re.exec(html);
  if (!m) return null;
  return { start: m.index, end: m.index + m[0].length };
}

/**
 * QA #05: injects the preview theme marker into artifact HTML so the chosen
 * Design preview theme (Light/Dark toggle) is honored regardless of the host
 * browser's `prefers-color-scheme`: an explicit `<meta name="color-scheme">`
 * tag, a `data-workbench-preview-theme` attribute plus inline
 * `color-scheme` style on <html>, `<style>` `@media (prefers-color-scheme)`
 * rewriting, and base surface/foreground variables.
 * Uses tag-aware HTML scanning so literal `<head>` / `<html>` / media strings
 * inside `<script>` or comments are never corrupted.
 */
export function injectPreviewTheme(
  html: string,
  theme: "dark" | "light",
): string {
  const styleTag = `<style id="workbench-preview-theme">${PREVIEW_THEME_OVERRIDE_CSS}</style>`;
  const metaTag = `<meta name="color-scheme" content="${theme}">`;

  interface Span {
    start: number;
    end: number;
  }
  interface StyleBodySpan extends Span {
    text: string;
  }

  let htmlOpen: Span | null = null;
  let headOpen: Span | null = null;
  let headClose: Span | null = null;
  const styleBodies: StyleBodySpan[] = [];

  let i = 0;
  while (i < html.length) {
    if (html.startsWith("<!--", i)) {
      const end = html.indexOf("-->", i + 4);
      i = end === -1 ? html.length : end + 3;
      continue;
    }
    if (html.startsWith("<!", i) || html.startsWith("<?", i)) {
      const end = html.indexOf(">", i + 2);
      i = end === -1 ? html.length : end + 1;
      continue;
    }
    if (html[i] === "<" && i + 1 < html.length && /[a-zA-Z/]/.test(html[i + 1])) {
      const nameMatch = html.slice(i).match(/^<(\/?)([a-zA-Z0-9-]+)/);
      if (!nameMatch) {
        i += 1;
        continue;
      }
      const isClosing = nameMatch[1] === "/";
      const tagName = nameMatch[2].toLowerCase();
      const tagEnd = findTagEnd(html, i + nameMatch[0].length);
      if (tagEnd === -1) break;
      const openEnd = tagEnd + 1;
      const tagText = html.slice(i, openEnd);
      const isSelfClosing = !isClosing && tagText.endsWith("/>");

      if (!isClosing && !isSelfClosing && (tagName === "script" || tagName === "textarea" || tagName === "title")) {
        const close = findClosingRawTag(html, openEnd, tagName);
        i = close ? close.end : html.length;
        continue;
      }
      if (!isClosing && !isSelfClosing && tagName === "style") {
        const close = findClosingRawTag(html, openEnd, "style");
        const bodyEnd = close ? close.start : html.length;
        if (!/\bid\s*=\s*["']?workbench-preview-theme["']?/i.test(tagText)) {
          styleBodies.push({
            start: openEnd,
            end: bodyEnd,
            text: rewriteMediaColorScheme(html.slice(openEnd, bodyEnd), theme),
          });
        }
        i = close ? close.end : html.length;
        continue;
      }

      if (!isClosing && tagName === "html" && !htmlOpen) {
        htmlOpen = { start: i, end: openEnd };
      } else if (!isClosing && tagName === "head" && !headOpen) {
        headOpen = { start: i, end: openEnd };
      } else if (isClosing && tagName === "head" && headOpen && !headClose) {
        headClose = { start: i, end: openEnd };
      }

      i = openEnd;
      continue;
    }
    i += 1;
  }

  interface Replacement {
    start: number;
    end: number;
    text: string;
  }
  const replacements: Replacement[] = styleBodies.map((s) => ({
    start: s.start,
    end: s.end,
    text: s.text,
  }));

  if (!htmlOpen && !headOpen) {
    // Fragment without <html> or <head>: apply any style rewrites first, then wrap.
    let body = html;
    for (let idx = replacements.length - 1; idx >= 0; idx -= 1) {
      const r = replacements[idx];
      body = body.slice(0, r.start) + r.text + body.slice(r.end);
    }
    return `<!doctype html><html data-workbench-preview-theme="${theme}" style="color-scheme: ${theme}"><head><meta charset="utf-8">${metaTag}${styleTag}</head><body>${body}</body></html>`;
  }

  if (htmlOpen) {
    const updatedHtmlTag = upsertHtmlTagAttributes(
      html.slice(htmlOpen.start, htmlOpen.end),
      theme,
    );
    if (headOpen) {
      replacements.push({
        start: htmlOpen.start,
        end: htmlOpen.end,
        text: updatedHtmlTag,
      });
    } else {
      replacements.push({
        start: htmlOpen.start,
        end: htmlOpen.end,
        text: `${updatedHtmlTag}<head>${metaTag}${styleTag}</head>`,
      });
    }
  }

  if (headOpen) {
    if (headClose) {
      replacements.push({
        start: headOpen.end,
        end: headOpen.end,
        text: metaTag,
      });
      replacements.push({
        start: headClose.start,
        end: headClose.start,
        text: styleTag,
      });
    } else {
      replacements.push({
        start: headOpen.end,
        end: headOpen.end,
        text: `${metaTag}${styleTag}`,
      });
    }
  }

  // Apply replacements from back to front so earlier indices stay valid.
  // When two inserts share the exact same index (impossible here because
  // headOpen.end !== headClose.start), preserve order deterministically.
  replacements.sort((a, b) => b.start - a.start || b.end - a.end);
  let out = html;
  for (const r of replacements) {
    out = out.slice(0, r.start) + r.text + out.slice(r.end);
  }

  if (!htmlOpen && headOpen) {
    return `<!doctype html><html data-workbench-preview-theme="${theme}" style="color-scheme: ${theme}">${out}</html>`;
  }
  return out;
}

/* -------------------------------------------------------------------------- */
/* DesignSidebar                                                              */
/* -------------------------------------------------------------------------- */

export interface DesignSidebarProps {
  project: Project | null;
  thread: Thread | null;
  artifacts: VisualArtifact[];
  selectedArtifactId: string | null;
  previewStatus: PreviewStatusResponse | null;
  stageKind: "mockup" | "live";
  onSelectArtifact: (artifactId: string) => void;
  onSelectStageKind: (kind: "mockup" | "live") => void;
  onNewMockup: () => void;
  onOpenLiveUrl: (url: string) => void;
  onBackToProjects: () => void;
  /** QA #12: one-click "start a fresh standalone design thread" action. */
  onNewDesignThread: () => void;
}

export function DesignSidebar({
  project,
  thread,
  artifacts,
  selectedArtifactId,
  previewStatus,
  stageKind,
  onSelectArtifact,
  onSelectStageKind,
  onNewMockup,
  onOpenLiveUrl,
  onBackToProjects,
  onNewDesignThread,
}: DesignSidebarProps) {
  const [urlOpen, setUrlOpen] = useState(false);
  const [urlDraft, setUrlDraft] = useState("http://127.0.0.1:3000");

  const { stacks, byId } = useMemo(
    () => buildArtifactStacks(artifacts),
    [artifacts],
  );

  const selectedRev = useMemo(() => {
    if (selectedArtifactId && byId.has(selectedArtifactId)) {
      return byId.get(selectedArtifactId)!;
    }
    return stacks[0]?.latest ?? null;
  }, [selectedArtifactId, byId, stacks]);

  const liveTabs = previewStatus?.tabs ?? [];

  const handleOpenUrlSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    const raw = urlDraft.trim();
    if (!raw) return;
    const normalized = /^https?:\/\//i.test(raw) ? raw : `http://${raw}`;
    onOpenLiveUrl(normalized);
    onSelectStageKind("live");
    setUrlOpen(false);
  };

  return (
    <div className="design-sidebar" data-design-sidebar>
      <div className="design-rail-tether">
        <div className="design-rail-tether-top">
          <span className="design-rail-project">
            <FolderIcon />
            <span className="design-rail-project-name">
              {project ? projectDisplayName(project) : "No project"}
            </span>
          </span>
          <button
            type="button"
            className="btn-ghost"
            onClick={onBackToProjects}
            title="Back to Projects"
          >
            <BackIcon />
            <span>Projects</span>
          </button>
        </div>

        {thread ? (
          <>
            {/* QA #12: keep `.design-rail-thread` strictly on the single rail
                title element with the exact thread title text. */}
            <div
              className="design-rail-thread"
              data-design-thread-indicator
              title={`Design prompts go to the "${threadDisplayTitle(thread)}" conversation`}
            >
              {threadDisplayTitle(thread)}
            </div>
            {thread.branch && (
              <div className="design-rail-branch mono" title={thread.branch}>
                <BranchIcon />
                <span>{thread.branch}</span>
              </div>
            )}
          </>
        ) : (
          <div className="design-rail-empty-hint">
            Select or start a thread in Projects to tether mockups and live browser previews.
          </div>
        )}
      </div>

      <div className="design-rail-actions">
        <button
          type="button"
          className="design-rail-action-btn"
          data-design-new-mockup
          onClick={onNewMockup}
          title="Seed a new mockup prompt"
        >
          <PlusIcon />
          <span>New Mockup</span>
        </button>
        <button
          type="button"
          className="design-rail-action-btn"
          data-design-open-url
          aria-expanded={urlOpen}
          disabled={!thread}
          onClick={() => setUrlOpen((v) => !v)}
          title={thread ? "Open a live URL in Preview" : "Select a thread first"}
        >
          <PlusIcon />
          <span>Live URL</span>
        </button>
        <button
          type="button"
          className="design-rail-action-btn"
          data-design-new-thread
          onClick={onNewDesignThread}
          title="Start a fresh standalone design conversation"
        >
          <PlusIcon />
          <span>New design thread</span>
        </button>
      </div>

      {/* QA #12: make the bound conversation explicit below the rail toolbar
          using a distinct class so `.design-rail-thread` stays unique. */}
      {thread && (
        <div
          className="design-toolbar-thread"
          title={`Design prompts go to "${threadDisplayTitle(thread)}"`}
        >
          <span className="design-rail-thread-label">Thread:</span>{" "}
          <span className="design-rail-thread-name">
            {threadDisplayTitle(thread)}
          </span>
        </div>
      )}

      {urlOpen && (
        <form className="design-rail-url-form" onSubmit={handleOpenUrlSubmit}>
          <input
            type="text"
            className="input mono design-rail-url-input"
            value={urlDraft}
            onChange={(e) => setUrlDraft(e.target.value)}
            placeholder="http://127.0.0.1:3000"
            aria-label="Live preview URL"
            autoFocus
            onKeyDown={(e) => {
              if (e.key === "Escape") {
                setUrlOpen(false);
              }
            }}
          />
          <div className="design-rail-url-row">
            <button type="submit" className="btn btn-primary btn-mini">
              Open
            </button>
            <button
              type="button"
              className="btn btn-quiet btn-mini"
              onClick={() => setUrlOpen(false)}
            >
              Cancel
            </button>
          </div>
        </form>
      )}

      <div className="design-rail-section">
        <div className="design-rail-section-head">
          <span className="label">Mockup Stacks</span>
          <span className="meta mono">{stacks.length}</span>
        </div>

        {stacks.length === 0 ? (
          <div className="design-rail-empty">
            No visual mockups yet. Describe a layout, screen, or component in
            the box below to generate one.
          </div>
        ) : (
          <div className="design-stack-list">
            {stacks.map((stack) => {
              const stackActive =
                stageKind === "mockup" &&
                selectedRev?.stackKey === stack.key;
              return (
                <div
                  key={stack.key}
                  className={`design-stack${stackActive ? " active" : ""}`}
                >
                  <button
                    type="button"
                    className="design-stack-head"
                    onClick={() => {
                      onSelectArtifact(stack.latest.artifact.id);
                      onSelectStageKind("mockup");
                    }}
                    title={`${stack.title} (${stack.revisions.length} rev)`}
                  >
                    <span className="design-stack-title">{stack.title}</span>
                    {/* QA #14: with a single revision the head pill already
                        reads "v1", so no duplicated badge / one-item row. */}
                    {stack.revisions.length > 1 && (
                      <span className="design-stack-latest mono">
                        v{stack.latest.revNumber}
                      </span>
                    )}
                  </button>
                  {stack.revisions.length > 1 && (
                  <div className="design-rev-row">
                    {stack.revisions.map((rev) => {
                      const isRevActive =
                        stageKind === "mockup" &&
                        selectedRev?.artifact.id === rev.artifact.id;
                      return (
                        <button
                          key={rev.artifact.id}
                          type="button"
                          className={`design-rev-pill${isRevActive ? " active" : ""}`}
                          aria-pressed={isRevActive}
                          onClick={() => {
                            onSelectArtifact(rev.artifact.id);
                            onSelectStageKind("mockup");
                          }}
                          title={`${rev.artifact.title} — v${rev.revNumber}`}
                        >
                          v{rev.revNumber}
                        </button>
                      );
                    })}
                  </div>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </div>

      <div className="design-rail-section">
        <div className="design-rail-section-head">
          <span className="label">Live Preview</span>
          <span className="meta mono">{liveTabs.length}</span>
        </div>

        {liveTabs.length === 0 ? (
          <div className="design-rail-empty">No live tabs open</div>
        ) : (
          <div className="design-live-list">
            {liveTabs.map((tab) => {
              const { title, host } = tabDisplayLabel(tab);
              const isTabActive =
                stageKind === "live" &&
                (previewStatus?.active_tab_id === tab.tab_id ||
                  liveTabs.length === 1);
              return (
                <button
                  key={tab.tab_id}
                  type="button"
                  className={`design-live-tab${isTabActive ? " active" : ""}`}
                  onClick={() => onSelectStageKind("live")}
                  title={`${title} (${tab.url})`}
                >
                  <span
                    className={`dot ${
                      tab.control.owner === "human"
                        ? "design-owner-dot-human"
                        : "design-owner-dot-agent"
                    }`}
                  />
                  <span className="design-live-tab-meta">
                    <span className="design-live-tab-title">{title}</span>
                    <span className="design-live-tab-host mono">{host}</span>
                  </span>
                </button>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}

/* -------------------------------------------------------------------------- */
/* SandboxedArtifactFrame                                                     */
/* -------------------------------------------------------------------------- */

// Exported for unit tests (preview-theme injection regression check).
export function SandboxedArtifactFrame({
  artifact,
  iframeRef,
  onLoad,
  previewTheme,
}: {
  artifact: VisualArtifact;
  iframeRef: RefObject<HTMLIFrameElement | null>;
  onLoad: () => void;
  previewTheme: "dark" | "light";
}) {
  const isInlineUrl =
    artifact.html_url.startsWith("data:") || artifact.html_url.startsWith("blob:");

  const [html, setHtml] = useState<string | null>(null);
  const [err, setErr] = useState<string | null>(null);
  // Audit #2 P2: bumping this re-runs the load effect — a transient failure
  // (or a 401 after the shared token cache was invalidated) becomes one clean
  // click instead of a dead-end error string.
  const [attempt, setAttempt] = useState(0);
  const isUnauthorized =
    err !== null && (/\b401\b/.test(err) || /unauthorized/i.test(err));

  useEffect(() => {
    if (isInlineUrl) {
      setHtml(null);
      setErr(null);
      return;
    }
    let cancelled = false;
    setHtml(null);
    setErr(null);

    const loadHtml = async () => {
      if (artifact.thread_id && artifact.id) {
        return api.getArtifactHtml(artifact.thread_id, artifact.id);
      }
      const resp = await fetch(artifact.html_url, { credentials: "same-origin" });
      if (!resp.ok) {
        throw new Error(`HTTP ${resp.status}`);
      }
      return resp.text();
    };

    loadHtml()
      .then((doc) => {
        if (!cancelled) setHtml(doc);
      })
      .catch((e) => {
        if (!cancelled) {
          setErr(e instanceof Error ? e.message : String(e));
        }
      });

    return () => {
      cancelled = true;
    };
  }, [artifact.thread_id, artifact.id, artifact.html_url, isInlineUrl, attempt]);

  if (err !== null) {
    return (
      <div className="design-frame-error" data-design-frame-error={artifact.id}>
        <div>
          {isUnauthorized
            ? "Sign-in expired while loading this artifact (401). Retry to refresh the session."
            : `Failed to load visual artifact: ${err}`}
        </div>
        <div className="design-frame-error-actions">
          <button
            type="button"
            className="btn btn-primary"
            data-design-frame-retry={artifact.id}
            onClick={() => {
              setErr(null);
              setHtml(null);
              setAttempt((n) => n + 1);
            }}
          >
            {isUnauthorized ? "Re-authenticate & retry" : "Retry"}
          </button>
        </div>
      </div>
    );
  }

  if (isInlineUrl) {
    return (
      <iframe
        ref={iframeRef}
        className="design-iframe"
        sandbox="allow-scripts"
        title={artifact.title}
        src={artifact.html_url}
        style={{ minHeight: `${Math.max(360, artifact.height || 480)}px` }}
        onLoad={onLoad}
      />
    );
  }

  if (html === null) {
    return <div className="design-frame-loading">Loading visual artifact…</div>;
  }

  return (
    <iframe
      ref={iframeRef}
      className="design-iframe"
      sandbox="allow-scripts"
      title={artifact.title}
      srcDoc={injectPreviewTheme(html, previewTheme)}
      style={{ minHeight: `${Math.max(360, artifact.height || 480)}px` }}
      onLoad={onLoad}
    />
  );
}

/* -------------------------------------------------------------------------- */
/* DesignStudio                                                               */
/* -------------------------------------------------------------------------- */

export interface DesignStudioProps {
  project: Project | null;
  thread: Thread | null;
  artifacts: VisualArtifact[];
  selectedArtifactId: string | null;
  onSelectArtifact: (artifactId: string) => void;
  stageKind: "mockup" | "live";
  onSelectStageKind: (kind: "mockup" | "live") => void;
  previewStatus: PreviewStatusResponse | null;
  onPreviewStatusChange: (next: PreviewStatusResponse) => void;
  onPreviewError: (msg: string) => void;
  isWorking: boolean;
  draftSeed?: string;
  onSendFeedback: (text: string) => Promise<void>;
  onStopTurn: () => Promise<void>;
  onBackToProjects: (approvedArtifact?: VisualArtifact | null) => void;
  /** QA #12: opt into a clean standalone design conversation in one click. */
  onNewDesignThread: () => void;
  /** Mobile: opens the sidebar drawer (the rail is hidden on phones). */
  onOpenRail?: () => void;
}

export function DesignStudio({
  project,
  thread,
  artifacts,
  selectedArtifactId,
  onSelectArtifact,
  stageKind,
  onSelectStageKind,
  previewStatus,
  onPreviewStatusChange,
  onPreviewError,
  isWorking,
  draftSeed,
  onSendFeedback,
  onStopTurn,
  onBackToProjects,
  onNewDesignThread,
  onOpenRail,
}: DesignStudioProps) {
  // `project` is part of the public prop contract (the parent always passes
  // it) but the sidebar rail already surfaces the project name; the main
  // empty card no longer interpolates it.
  void project;
  const [viewportPreset, setViewportPreset] = useState<ViewportPresetId>("fit");
  // Wave 3C: phone widths (<= 760px) collapse the preset button row into one
  // compact <select> so long labels ("Mobile 390") never clip mid-word.
  const [narrowViewport, setNarrowViewport] = useState<boolean>(() =>
    typeof window !== "undefined" && typeof window.matchMedia === "function"
      ? window.matchMedia("(max-width: 760px)").matches
      : false,
  );
  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
      return;
    }
    const mq = window.matchMedia("(max-width: 760px)");
    const onChange = (e: MediaQueryListEvent): void => setNarrowViewport(e.matches);
    setNarrowViewport(mq.matches);
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, []);
  const [previewTheme, setPreviewTheme] = useState<"dark" | "light">(() =>
    effectiveTheme(),
  );
  const [compareEnabled, setCompareEnabled] = useState(false);
  const [compareArtifactId, setCompareArtifactId] = useState<string>("");
  const [pinMode, setPinMode] = useState(false);
  const [pinsByArtifact, setPinsByArtifact] = useState<Record<string, DesignPin[]>>({});
  const [activePinId, setActivePinId] = useState<number | null>(null);
  const [draft, setDraft] = useState("");
  const [sending, setSending] = useState(false);
  const [stopping, setStopping] = useState(false);
  const [sendError, setSendError] = useState<string | null>(null);
  // Live send-key preference so mod+Enter actually sends here too.
  const [sendKey, setSendKey] = useState<"enter" | "mod-enter">("enter");
  // Live ref mirror for the shell's shouldSubmitOnKeyDown contract.
  const sendKeyRef = useRef(sendKey);
  useEffect(
    () =>
      subscribePreferences((prefs) => {
        setSendKey(prefs.sendKey);
        sendKeyRef.current = prefs.sendKey;
      }),
    [],
  );

  const iframeRef = useRef<HTMLIFrameElement | null>(null);
  const compareIframeRef = useRef<HTMLIFrameElement | null>(null);
  const composerInputRef = useRef<HTMLTextAreaElement | null>(null);
  const pinInputRefs = useRef<Record<number, HTMLInputElement | null>>({});
  const pendingFocusPinIdRef = useRef<number | null>(null);
  const lastDraftSeedRef = useRef<string | undefined>(undefined);
  const pinModeRef = useRef(pinMode);
  pinModeRef.current = pinMode;
  const stageKindRef = useRef(stageKind);
  stageKindRef.current = stageKind;

  const { stacks, byId, orderedNewestFirst } = useMemo(
    () => buildArtifactStacks(artifacts),
    [artifacts],
  );

  const selectedRev = useMemo(() => {
    if (selectedArtifactId && byId.has(selectedArtifactId)) {
      return byId.get(selectedArtifactId)!;
    }
    return orderedNewestFirst[0] ?? null;
  }, [selectedArtifactId, byId, orderedNewestFirst]);

  const selectedArtifact = selectedRev?.artifact ?? null;

  const canCompare = orderedNewestFirst.length >= 2;
  const effectiveCompare = compareEnabled && canCompare && stageKind === "mockup";

  // Pick a sensible default Compare B artifact (previous revision in same stack, or another artifact).
  useEffect(() => {
    if (!selectedArtifact || orderedNewestFirst.length < 2) {
      setCompareArtifactId("");
      return;
    }
    if (
      compareArtifactId &&
      compareArtifactId !== selectedArtifact.id &&
      byId.has(compareArtifactId)
    ) {
      return;
    }
    const stack = stacks.find((s) => s.key === selectedRev?.stackKey);
    if (stack && stack.revisions.length >= 2) {
      const idx = stack.revisions.findIndex(
        (r) => r.artifact.id === selectedArtifact.id,
      );
      const prev =
        idx > 0 ? stack.revisions[idx - 1] : stack.revisions[stack.revisions.length - 1];
      if (prev && prev.artifact.id !== selectedArtifact.id) {
        setCompareArtifactId(prev.artifact.id);
        return;
      }
    }
    const fallback = orderedNewestFirst.find(
      (r) => r.artifact.id !== selectedArtifact.id,
    );
    setCompareArtifactId(fallback?.artifact.id ?? "");
  }, [selectedArtifact, selectedRev, orderedNewestFirst, stacks, byId, compareArtifactId]);

  const compareRev = useMemo(() => {
    if (!effectiveCompare) return null;
    if (compareArtifactId && byId.has(compareArtifactId)) {
      return byId.get(compareArtifactId)!;
    }
    return orderedNewestFirst.find((r) => r.artifact.id !== selectedArtifact?.id) ?? null;
  }, [effectiveCompare, compareArtifactId, byId, orderedNewestFirst, selectedArtifact?.id]);

  // Sync draftSeed changes from parent into the docked composer.
  useEffect(() => {
    if (draftSeed !== undefined && draftSeed !== lastDraftSeedRef.current) {
      lastDraftSeedRef.current = draftSeed;
      if (draftSeed.trim()) {
        setDraft(draftSeed);
        composerInputRef.current?.focus();
      }
    }
  }, [draftSeed]);

  const pins = useMemo(() => {
    if (!selectedArtifact) return [];
    return pinsByArtifact[selectedArtifact.id] ?? [];
  }, [pinsByArtifact, selectedArtifact]);

  // Focus newly dropped pin's inline note input.
  useEffect(() => {
    const targetId = pendingFocusPinIdRef.current;
    if (targetId === null) return;
    const input = pinInputRefs.current[targetId];
    if (input) {
      pendingFocusPinIdRef.current = null;
      input.focus();
    }
  }, [pins]);

  const postTheme = useCallback(
    (win: Window | null | undefined, theme: "dark" | "light") => {
      if (!win) return;
      win.postMessage({ type: "workbench:theme", theme }, "*");
    },
    [],
  );

  const postPinMode = useCallback(
    (win: Window | null | undefined, enabled: boolean) => {
      if (!win) return;
      win.postMessage({ type: "workbench:pin-mode", enabled }, "*");
    },
    [],
  );

  // Sync previewTheme live to both primary and compare iframes.
  useEffect(() => {
    postTheme(iframeRef.current?.contentWindow, previewTheme);
    postTheme(compareIframeRef.current?.contentWindow, previewTheme);
  }, [previewTheme, postTheme]);

  // Sync pinMode live to primary iframe.
  useEffect(() => {
    postPinMode(
      iframeRef.current?.contentWindow,
      stageKind === "mockup" && Boolean(selectedArtifact) && pinMode,
    );
  }, [pinMode, stageKind, selectedArtifact, postPinMode]);

  const handlePrimaryLoad = useCallback(() => {
    const win = iframeRef.current?.contentWindow;
    postTheme(win, previewTheme);
    postPinMode(
      win,
      stageKind === "mockup" && Boolean(selectedArtifact) && pinMode,
    );
  }, [postTheme, postPinMode, previewTheme, stageKind, selectedArtifact, pinMode]);

  const handleCompareLoad = useCallback(() => {
    postTheme(compareIframeRef.current?.contentWindow, previewTheme);
  }, [postTheme, previewTheme]);

  // Strict message bridge listener for workbench:pin-click from primary sandboxed iframe.
  useEffect(() => {
    if (!pinMode || stageKind !== "mockup" || !selectedArtifact) {
      return;
    }
    const onMessage = (ev: MessageEvent) => {
      if (!pinModeRef.current || stageKindRef.current !== "mockup") return;
      const primaryWin = iframeRef.current?.contentWindow;
      if (!primaryWin || ev.source !== primaryWin) return;
      if (!selectedArtifact) return;
      const data = ev.data as Record<string, unknown> | null | undefined;
      if (!data || typeof data !== "object" || data.type !== "workbench:pin-click") {
        return;
      }
      const rawRect =
        data.rect && typeof data.rect === "object"
          ? (data.rect as Record<string, unknown>)
          : {};
      const selector =
        typeof data.selector === "string" ? data.selector.slice(0, 240) : "";
      const tag = typeof data.tag === "string" ? data.tag.slice(0, 32) : "";
      const text = typeof data.text === "string" ? data.text.slice(0, 120) : "";

      const xPct = clampPct(data.xPct);
      const yPct = clampPct(data.yPct);
      const vxPct = clampPct(data.vxPct);
      const vyPct = clampPct(data.vyPct);
      const rect = {
        x: safeInt(rawRect.x),
        y: safeInt(rawRect.y),
        width: safeInt(rawRect.width, 0),
        height: safeInt(rawRect.height, 0),
      };

      const artifactId = selectedArtifact.id;
      setPinsByArtifact((prev) => {
        const existing = prev[artifactId] ?? [];
        if (existing.length >= MAX_PINS_PER_ARTIFACT) {
          return prev;
        }
        const nextId = existing.reduce((max, p) => Math.max(max, p.id), 0) + 1;
        pendingFocusPinIdRef.current = nextId;
        setActivePinId(nextId);
        return {
          ...prev,
          [artifactId]: [
            ...existing,
            {
              id: nextId,
              selector,
              tag,
              text,
              xPct,
              yPct,
              vxPct,
              vyPct,
              rect,
              note: "",
            },
          ],
        };
      });
    };

    window.addEventListener("message", onMessage);
    return () => window.removeEventListener("message", onMessage);
  }, [selectedArtifact, pinMode, stageKind]);

  const updatePinNote = (pinId: number, note: string) => {
    if (!selectedArtifact) return;
    const artifactId = selectedArtifact.id;
    setPinsByArtifact((prev) => ({
      ...prev,
      [artifactId]: (prev[artifactId] ?? []).map((p) =>
        p.id === pinId ? { ...p, note } : p,
      ),
    }));
  };

  const removePin = (pinId: number) => {
    if (!selectedArtifact) return;
    const artifactId = selectedArtifact.id;
    setPinsByArtifact((prev) => ({
      ...prev,
      [artifactId]: (prev[artifactId] ?? []).filter((p) => p.id !== pinId),
    }));
    if (activePinId === pinId) {
      setActivePinId(null);
    }
  };

  const clearPinsForCurrent = () => {
    if (!selectedArtifact) return;
    const artifactId = selectedArtifact.id;
    setPinsByArtifact((prev) => {
      if (!prev[artifactId]?.length) return prev;
      const next = { ...prev };
      delete next[artifactId];
      return next;
    });
    setActivePinId(null);
  };

  const injectPinsIntoDraft = () => {
    if (!selectedArtifact || pins.length === 0) return;
    const formatted = formatPinsForComposer(selectedArtifact.title, pins);
    if (!formatted) return;
    setDraft((prev) => {
      const trimmed = prev.trim();
      if (!trimmed) return formatted;
      if (trimmed.includes(formatted)) return prev;
      return `${trimmed}\n\n${formatted}`;
    });
    composerInputRef.current?.focus();
  };

  const handleSend = async (overridePinsOnly = false) => {
    if (!thread || sending) return;
    const pinBlock =
      selectedArtifact && pins.length > 0
        ? formatPinsForComposer(selectedArtifact.title, pins)
        : "";
    const trimmedDraft = overridePinsOnly ? "" : draft.trim();
    let payload = "";
    if (trimmedDraft && pinBlock) {
      payload = trimmedDraft.includes(pinBlock)
        ? trimmedDraft
        : `${trimmedDraft}\n\n${pinBlock}`;
    } else {
      payload = trimmedDraft || pinBlock;
    }
    if (!payload) return;

    setSending(true);
    setSendError(null);
    try {
      await onSendFeedback(payload);
      if (!overridePinsOnly) {
        setDraft("");
      }
      if (pins.length > 0) {
        clearPinsForCurrent();
      }
    } catch (e) {
      setSendError(e instanceof Error ? e.message : String(e));
    } finally {
      setSending(false);
    }
  };

  const handleStop = async () => {
    if (stopping) return;
    setStopping(true);
    setSendError(null);
    try {
      await onStopTurn();
    } catch (e) {
      setSendError(e instanceof Error ? e.message : String(e));
    } finally {
      setStopping(false);
    }
  };

  const onComposerKeyDown = (e: ReactKeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key !== "Enter" || e.nativeEvent.isComposing) return;
    // Wave 3A: the shell's shouldSubmitOnKeyDown owns the idle send
    // decision (one contract across all five composers); resolveEnterAction
    // keeps the running-turn path identical to Chat.
    const action = resolveEnterAction({
      running: isWorking,
      shiftKey: e.shiftKey,
      altKey: e.altKey,
      ctrlKey: e.ctrlKey,
      metaKey: e.metaKey,
      sendKey: sendKeyRef.current,
    });
    if (
      action.kind === "send" &&
      shouldSubmitOnKeyDown(
        {
          key: e.key,
          shiftKey: e.shiftKey,
          altKey: e.altKey,
          ctrlKey: e.ctrlKey,
          metaKey: e.metaKey,
          isComposing: e.nativeEvent.isComposing,
        },
        sendKeyRef.current,
      )
    ) {
      e.preventDefault();
      void handleSend(false);
    }
  };

  const activePreset =
    VIEWPORT_PRESETS.find((p) => p.id === viewportPreset) ?? VIEWPORT_PRESETS[0];

  const canSend =
    Boolean(thread) &&
    !sending &&
    (draft.trim().length > 0 || (stageKind === "mockup" && pins.length > 0));

  return (
    <section className="design-studio" data-design-studio>
      {/* Top Toolbar */}
      <header className="design-toolbar">
        {onOpenRail ? (
          <button
            type="button"
            className="icon-btn mobile-only"
            aria-label="open chats menu"
            data-design-mobile-menu
            onClick={onOpenRail}
          >
            <MenuIcon />
          </button>
        ) : null}
        <div className="design-toolbar-identity">
          {isWorking && <span className="dot dot-live" title="Agent running" />}
          <h2 className="design-toolbar-title">
            {stageKind === "live"
              ? "Live Browser"
              : selectedArtifact?.title || "Design Studio"}
          </h2>
          {stageKind === "mockup" && selectedRev && (
            <span className="design-rev-badge" title={selectedRev.stackTitle}>
              v{selectedRev.revNumber}
            </span>
          )}
          {/* QA #12: make the bound conversation explicit — Design never
              silently inherits an unrelated coding thread. */}
          {thread && (
            <span
              className="design-thread-pill"
              data-design-thread-pill
              title={`Design prompts go to the "${threadDisplayTitle(thread)}" conversation`}
            >
              <span className="design-thread-pill-label">Thread:</span>{" "}
              {threadDisplayTitle(thread)}
            </span>
          )}
          {/* QA #14: a single revision already reads as "v1" on the badge
              above, so the version row only appears when the selected
              stack has multiple versions — never a duplicated v1. */}
          {stageKind === "mockup" && selectedRev &&
            selectedRev.stackKey &&
            stacks.find((s) => s.key === selectedRev.stackKey) &&
            stacks.find((s) => s.key === selectedRev.stackKey)!.revisions
              .length > 1 && (
              <span
                className="design-version-select"
                data-design-version-select
                title={`Version ${selectedRev.revNumber} of ${stacks.find((s) => s.key === selectedRev.stackKey)!.revisions.length}`}
              >
                {stacks
                  .find((s) => s.key === selectedRev.stackKey)!
                  .revisions.map((rev) => (
                    <span
                      key={rev.artifact.id}
                      className={`design-version-pill${
                        rev.artifact.id === selectedArtifact?.id ? " active" : ""
                      }`}
                    >
                      v{rev.revNumber}
                    </span>
                  ))}
              </span>
            )}
        </div>

        <div className="design-toolbar-controls">
          <div className="design-seg" role="group" aria-label="Stage view">
            <button
              type="button"
              className={`design-seg-btn${stageKind === "mockup" ? " active" : ""}`}
              data-design-stage-mockup
              aria-pressed={stageKind === "mockup"}
              onClick={() => onSelectStageKind("mockup")}
            >
              Mockup
            </button>
            <button
              type="button"
              className={`design-seg-btn${stageKind === "live" ? " active" : ""}`}
              data-design-stage-live
              aria-pressed={stageKind === "live"}
              onClick={() => onSelectStageKind("live")}
            >
              Live Preview
            </button>
          </div>

          {stageKind === "mockup" && (
            <>
              {narrowViewport ? (
                <div className="design-viewport-select-wrap" data-design-viewport={viewportPreset}>
                  <select
                    className="input design-viewport-select"
                    aria-label="Viewport"
                    value={viewportPreset}
                    onChange={(e) =>
                      setViewportPreset(e.target.value as ViewportPresetId)
                    }
                  >
                    {VIEWPORT_PRESETS.map((preset) => (
                      <option key={preset.id} value={preset.id}>
                        {preset.label}
                      </option>
                    ))}
                  </select>
                </div>
              ) : (
                <div
                  className="design-seg"
                  role="group"
                  aria-label="Viewport preset"
                  data-design-viewport={viewportPreset}
                >
                  {VIEWPORT_PRESETS.map((preset) => (
                    <button
                      key={preset.id}
                      type="button"
                      className={`design-seg-btn${
                        viewportPreset === preset.id ? " active" : ""
                      }`}
                      aria-pressed={viewportPreset === preset.id}
                      onClick={() => setViewportPreset(preset.id)}
                    >
                      {preset.label}
                    </button>
                  ))}
                </div>
              )}

              <button
                type="button"
                className="design-tool-btn"
                data-design-theme-toggle
                aria-pressed={previewTheme === "dark"}
                onClick={() =>
                  setPreviewTheme((t) => (t === "dark" ? "light" : "dark"))
                }
                title="Toggle artifact preview theme (Dark / Light)"
              >
                <span>{previewTheme === "dark" ? "Dark" : "Light"}</span>
              </button>

              {canCompare ? (
                <button
                  type="button"
                  className={`design-tool-btn${effectiveCompare ? " active" : ""}`}
                  data-design-compare-toggle
                  aria-pressed={effectiveCompare}
                  onClick={() => setCompareEnabled((v) => !v)}
                  title="Compare two revisions side-by-side"
                >
                  <span>Compare</span>
                </button>
              ) : null}

              {effectiveCompare && (
                <select
                  className="input design-compare-select"
                  aria-label="Compare B artifact"
                  value={compareRev?.artifact.id ?? ""}
                  onChange={(e) => setCompareArtifactId(e.target.value)}
                >
                  {orderedNewestFirst.map((rev) => (
                    <option key={rev.artifact.id} value={rev.artifact.id}>
                      v{rev.revNumber} · {rev.artifact.title}
                    </option>
                  ))}
                </select>
              )}

              <button
                type="button"
                className={`design-tool-btn design-pin-btn${
                  pinMode ? " active" : ""
                }${pins.length > 0 ? " has-pins" : ""}`}
                data-design-pin-toggle
                aria-pressed={pinMode}
                disabled={!selectedArtifact}
                onClick={() => setPinMode((v) => !v)}
                title="Click anywhere on the mockup to drop a numbered feedback pin"
              >
                <span>Pin Feedback</span>
                {pins.length > 0 && (
                  <span className="design-pin-count">{pins.length}</span>
                )}
              </button>
            </>
          )}

          <button
            type="button"
            className="design-back-btn"
            data-design-back-projects
            onClick={() => onBackToProjects(selectedArtifact)}
            title={
              selectedArtifact
                ? `Return to Projects mode with "${selectedArtifact.title}" approved`
                : "Return to Projects mode"
            }
          >
            <BackIcon />
            <span>Back to Projects</span>
          </button>
        </div>
      </header>

      {sendError && (
        <div className="banner design-error-banner" role="alert">
          <span className="banner-text">{sendError}</span>
          <button
            type="button"
            className="banner-x"
            aria-label="Dismiss error"
            onClick={() => setSendError(null)}
          >
            <CloseIcon />
          </button>
        </div>
      )}

      {/* Interactive Stage */}
      <div className="design-stage">
        {stageKind === "live" ? (
          thread ? (
            <div className="design-live-wrap">
              <PreviewPanel
                threadId={thread.id}
                status={previewStatus}
                onStatusChange={onPreviewStatusChange}
                onError={onPreviewError}
              />
            </div>
          ) : (
            <div className="design-stage-scroll">
              <div className="design-empty-card">
                <div className="design-empty-mark">◆</div>
                <div className="design-empty-title">Live Browser Preview</div>
                <p className="design-empty-desc">
                  Select or create a project thread first so the collaborative
                  Chromium session has a workspace to attach to.
                </p>
              </div>
            </div>
          )
        ) : !selectedArtifact ? (
          <div className="design-stage-scroll">
            <div className="design-empty-card">
              <div className="design-empty-mark">◆</div>
              <div className="design-empty-title">Design Studio</div>
              <p className="design-empty-desc">
                Describe a layout, screen, or component below to generate a
                live interactive preview.
              </p>
              {/* QA #12: one-click opt into a clean standalone design
                  conversation when this thread was inherited from coding. */}
              {thread && (
                <button
                  type="button"
                  className="btn btn-quiet design-new-thread-btn"
                  data-design-new-thread
                  onClick={onNewDesignThread}
                  title="Start a fresh, standalone design conversation"
                >
                  <PlusIcon />
                  <span>New design thread</span>
                </button>
              )}
              <div className="design-starters">
                {STARTER_PROMPTS.map((starter) => (
                  <button
                    key={starter.label}
                    type="button"
                    className="design-starter-btn"
                    onClick={() => {
                      setDraft(starter.prompt);
                      composerInputRef.current?.focus();
                    }}
                  >
                    <span className="design-starter-label">{starter.label}</span>
                    <span className="design-starter-hint">{starter.hint}</span>
                  </button>
                ))}
              </div>
            </div>
          </div>
        ) : effectiveCompare && compareRev ? (
          <div className="design-compare-grid">
            <div className="design-compare-pane">
              <div className="design-compare-pane-head">
                <span className="design-compare-label">Compare A</span>
                <select
                  className="input design-compare-select"
                  aria-label="Compare A artifact"
                  value={selectedArtifact.id}
                  onChange={(e) => onSelectArtifact(e.target.value)}
                >
                  {orderedNewestFirst.map((rev) => (
                    <option key={rev.artifact.id} value={rev.artifact.id}>
                      v{rev.revNumber} · {rev.artifact.title}
                    </option>
                  ))}
                </select>
              </div>
              <div
                className={`design-iframe-wrap${pinMode ? " pin-mode-active" : ""}`}
              >
                <SandboxedArtifactFrame
                  key={`a-${selectedArtifact.id}`}
                  artifact={selectedArtifact}
                  iframeRef={iframeRef}
                  onLoad={handlePrimaryLoad}
                  previewTheme={previewTheme}
                />
                {pins.length > 0 && (
                  <div className="design-pin-overlay">
                    {pins.map((pin) => (
                      <button
                        key={pin.id}
                        type="button"
                        className={`design-pin-marker${
                          activePinId === pin.id ? " active" : ""
                        }`}
                        style={{ left: `${pin.vxPct}%`, top: `${pin.vyPct}%` }}
                        onClick={() => {
                          setActivePinId(pin.id);
                          pinInputRefs.current[pin.id]?.focus();
                        }}
                        title={`Pin #${pin.id}: ${pin.selector}`}
                      >
                        {pin.id}
                      </button>
                    ))}
                  </div>
                )}
              </div>
            </div>

            <div className="design-compare-pane">
              <div className="design-compare-pane-head">
                <span className="design-compare-label">Compare B</span>
                <span className="meta mono">
                  {compareRev.artifact.title} · v{compareRev.revNumber}
                </span>
              </div>
              <div className="design-iframe-wrap">
                <SandboxedArtifactFrame
                  key={`b-${compareRev.artifact.id}`}
                  artifact={compareRev.artifact}
                  iframeRef={compareIframeRef}
                  onLoad={handleCompareLoad}
                  previewTheme={previewTheme}
                />
              </div>
            </div>
          </div>
        ) : (
          <div className="design-stage-scroll">
            <div
              className={`design-frame-shell${
                activePreset.width === null ? " design-frame-shell-fit" : ""
              }`}
              style={
                activePreset.width !== null
                  ? { width: `${activePreset.width}px` }
                  : undefined
              }
            >
              <div className="design-frame-head">
                {/* Wave 3C: the page header above already carries the session
                    title + rev badge, so the frame head keeps only the quiet
                    geometry/theme/pin-mode meta line. */}
                <span className="design-frame-head-meta mono">
                  {activePreset.width ? `${activePreset.width}px` : "100%"} ·{" "}
                  {previewTheme}
                  {pinMode ? " · pin mode" : ""}
                </span>
              </div>
              <div
                className={`design-iframe-wrap${pinMode ? " pin-mode-active" : ""}`}
              >
                <SandboxedArtifactFrame
                  key={selectedArtifact.id}
                  artifact={selectedArtifact}
                  iframeRef={iframeRef}
                  onLoad={handlePrimaryLoad}
                  previewTheme={previewTheme}
                />
                {pins.length > 0 && (
                  <div className="design-pin-overlay">
                    {pins.map((pin) => (
                      <button
                        key={pin.id}
                        type="button"
                        className={`design-pin-marker${
                          activePinId === pin.id ? " active" : ""
                        }`}
                        style={{ left: `${pin.vxPct}%`, top: `${pin.vyPct}%` }}
                        onClick={() => {
                          setActivePinId(pin.id);
                          pinInputRefs.current[pin.id]?.focus();
                        }}
                        title={`Pin #${pin.id}: ${pin.selector}`}
                      >
                        {pin.id}
                      </button>
                    ))}
                  </div>
                )}
              </div>
            </div>
          </div>
        )}
      </div>

      {/* Pins Tray */}
      {stageKind === "mockup" && pins.length > 0 && (
        <div className="design-pins-tray" data-design-pins-tray>
          <div className="design-pins-head">
            <span className="design-pins-title">
              Pinned Feedback ({pins.length})
            </span>
            <div className="design-pins-actions">
              <button
                type="button"
                className="btn-mini"
                data-design-inject-pins
                onClick={injectPinsIntoDraft}
              >
                Inject pins into prompt
              </button>
              {thread && (
                <button
                  type="button"
                  className="btn-mini btn-mini-accent"
                  disabled={sending}
                  onClick={() => void handleSend(true)}
                >
                  Send pins
                </button>
              )}
              <button
                type="button"
                className="btn-mini btn-mini-ghost"
                onClick={clearPinsForCurrent}
              >
                Clear
              </button>
            </div>
          </div>
          <div className="design-pins-list">
            {pins.map((pin) => (
              <div
                key={pin.id}
                className={`design-pin-row${activePinId === pin.id ? " active" : ""}`}
                onClick={() => setActivePinId(pin.id)}
              >
                <span className="design-pin-num">#{pin.id}</span>
                <div className="design-pin-meta">
                  <span
                    className="design-pin-sel"
                    title={`${pin.selector}${pin.text ? ` — "${pin.text}"` : ""}`}
                  >
                    {pin.selector || pin.tag || "element"}
                  </span>
                  <span className="design-pin-coords">
                    ({pin.xPct}%, {pin.yPct}%)
                  </span>
                </div>
                <input
                  ref={(el) => {
                    pinInputRefs.current[pin.id] = el;
                  }}
                  type="text"
                  className="input design-pin-note-input"
                  value={pin.note}
                  onChange={(e) => updatePinNote(pin.id, e.target.value)}
                  placeholder="Describe the visual change for this element…"
                  aria-label={`Note for pin #${pin.id}`}
                />
                <button
                  type="button"
                  className="icon-btn"
                  aria-label={`Remove pin #${pin.id}`}
                  onClick={(e) => {
                    e.stopPropagation();
                    removePin(pin.id);
                  }}
                  title="Remove pin"
                >
                  <CloseIcon />
                </button>
              </div>
            ))}
          </div>
        </div>
      )}

      {/* Docked Thread Composer */}
      <footer className="design-composer-dock" data-design-composer>
        {!thread && (
          <div className="design-composer-notice">
            Select or create a thread in Projects mode to send design prompts and
            visual feedback.
          </div>
        )}
        <ComposerShell
          formClassName="design-composer-box"
          topBanner={
            <div className="design-composer-foot">
              <span>
                {thread
                  ? `Tethered to ${threadDisplayTitle(thread)}`
                  : "No active thread"}
              </span>
            </div>
          }
          textarea={
            <textarea
              ref={composerInputRef}
              className="design-composer-input"
              value={draft}
              onChange={(e) => setDraft(e.target.value)}
              onKeyDown={onComposerKeyDown}
              rows={2}
              placeholder={
                thread
                  ? pins.length > 0
                    ? "Add overall direction (pinned feedback will be included automatically)…"
                    : selectedArtifact
                      ? "Describe a change to this mockup…"
                      : "Describe a layout or component…"
                  : "No active thread selected…"
              }
              aria-label="Design prompt"
            />
          }
          hint={
            isWorking
              ? "Working… Enter queues when supported"
              : composerSendHint(sendKey)
          }
          actions={
            <>
              {isWorking && (
                <button
                  type="button"
                  className="btn btn-stop"
                  disabled={stopping}
                  onClick={() => void handleStop()}
                  title="Stop current agent turn"
                >
                  <StopIcon />
                  <span>{stopping ? "Stopping…" : "Stop"}</span>
                </button>
              )}
              <button
                type="submit"
                className="btn btn-primary"
                data-design-send
                disabled={!canSend}
                title="Send design feedback to thread"
                // No onClick on purpose: the submit fires formProps.onSubmit
                // below — the one and only send trigger, so Enter-to-send
                // and the button can never double-fire.
              >
                <ArrowUpIcon />
                <span>
                  {sending
                    ? "Sending…"
                    : pins.length > 0 && stageKind === "mockup"
                      ? `Send (+${pins.length})`
                      : "Send"}
                </span>
              </button>
            </>
          }
          formProps={{
            onSubmit: () => {
              void handleSend(false);
            },
          }}
        >
          {/* The tethered-thread status rides the shell's banner row. */}
        </ComposerShell>
      </footer>
    </section>
  );
}
