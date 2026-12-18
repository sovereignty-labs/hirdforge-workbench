import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import {
  api,
  type Project,
  type Thread,
  type ThreadSearchHit,
} from "./api";
import type { ChatThread } from "./modesApi";
import { projectDisplayName, threadDisplayTitle } from "./appShared";
import type { ThreadLiveStatus } from "./liveStore";
import { isThreadWorking } from "./threadState";
import { BranchIcon, PlusIcon, SearchIcon } from "./ui";
import {
  ActivitySidebarIcon,
  ChatBubbleIcon,
  GearIcon,
  MoonIcon,
  PaletteActionIcon,
  PlusCircleIcon,
  SparkIcon,
  TomteIcon,
} from "./appIcons";

// The command bar (Ctrl/⌘+K) — Wave 2A (P1-9): a Raycast/Linear-style verb
// bar built on top of the thread jumper it grew from. Four groups, in order:
//
//   Actions — the shell verbs (switch mode, new thread/chat/Tomte, theme,
//     settings, git panel, pull requests), filterable by keyword;
//   Threads — every project thread EXCEPT Tomte and chat threads, so a Tomte
//     is never mislabelled under a project name (those get their own groups);
//   Chats — chat threads, in their own group;
//   Tomtes — the standing Tomtes, including project-less ones, jumping
//     straight to #tomte/<id>.
//
// Every word typed must match (AND). Arrow keys move, Enter picks, Escape
// closes. The workbench-polish Ctrl+K E2E asserts only that the first row is
// the typed thread and that Enter/Esc behave — the verb order keeps that.
export interface PaletteAction {
  id: string;
  label: string;
  keywords: string;
}

/** The shell verbs the command bar offers, in list order (pure data). */
export const PALETTE_ACTIONS: readonly PaletteAction[] = [
  {
    id: "mode-projects",
    label: "Switch to Projects",
    keywords: "switch mode projects rail threads board",
  },
  {
    id: "mode-chat",
    label: "Switch to Chat",
    keywords: "switch mode chat conversations ask",
  },
  {
    id: "mode-design",
    label: "Switch to Design",
    keywords: "switch mode design studio mockup artifact",
  },
  {
    id: "mode-tomte",
    label: "Switch to Tomtes",
    keywords: "switch mode tomtes agents fleet standing",
  },
  {
    id: "new-thread",
    label: "New thread",
    keywords: "new create start thread composer work",
  },
  {
    id: "new-chat",
    label: "New chat",
    keywords: "new create chat conversation ask question",
  },
  {
    id: "new-tomte",
    label: "New Tomte",
    keywords: "new create tomte agent standing fleet",
  },
  {
    id: "toggle-theme",
    label: "Toggle theme (light / dark)",
    keywords: "theme skin dark light appearance mode toggle",
  },
  {
    id: "open-settings",
    label: "Open Settings",
    keywords: "settings preferences harnesses appearance endpoints",
  },
  {
    id: "open-git",
    label: "Open Git Panel",
    keywords: "git panel worktree diff commit merge branch",
  },
  {
    id: "open-prs",
    label: "Open Pull Requests",
    keywords: "pull requests prs forge link watch merge",
  },
];

/** Pure: every word of the query (ANDed) appears in the haystack. */
export function queryMatches(query: string, haystack: string): boolean {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean);
  return words.every((w) => haystack.toLowerCase().includes(w));
}

type PaletteItem =
  | { kind: "action"; action: PaletteAction }
  | {
      kind: "thread";
      project: Project;
      thread: Thread;
      live: boolean;
      held: boolean;
    }
  | { kind: "chat"; chat: ChatThread; live: boolean }
  | {
      kind: "tomte";
      tomte: { id: string; name: string; role: string; project_ids?: string[] };
      subtitle: string;
    }
  | { kind: "search"; hit: ThreadSearchHit; projectName: string };

export function ThreadPalette({
  projects,
  threads,
  live,
  chats = [],
  tomtes = [],
  onClose,
  onPick,
  onAction,
}: {
  projects: Project[];
  threads: Record<string, Thread[]>;
  live: Record<string, ThreadLiveStatus>;
  chats?: ChatThread[];
  tomtes?: { id: string; name: string; role: string; project_ids?: string[] }[];
  onClose: () => void;
  onPick: (projectId: string, threadId: string) => void;
  onAction?: (actionId: string) => void;
}) {
  const [query, setQuery] = useState("");
  const [cursor, setCursor] = useState(0);
  const [searchHits, setSearchHits] = useState<ThreadSearchHit[]>([]);
  const listRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const q = query.trim();
    if (q.length < 2) {
      setSearchHits([]);
      return;
    }
    let cancelled = false;
    const timer = window.setTimeout(() => {
      api
        .searchThreads(q, { includeArchived: true, limit: 12 })
        .then((res) => {
          if (!cancelled) setSearchHits(res.results ?? []);
        })
        .catch(() => {
          if (!cancelled) setSearchHits([]);
        });
    }, 180);
    return () => {
      cancelled = true;
      window.clearTimeout(timer);
    };
  }, [query]);

  const items = useMemo((): PaletteItem[] => {
    const rows: PaletteItem[] = [];
    for (const a of PALETTE_ACTIONS) {
      if (queryMatches(query, `${a.label} ${a.keywords}`)) {
        rows.push({ kind: "action", action: a });
      }
    }
    // Thread rows: held first, then live, then the rest; newest first within
    // a rank. Tomte and chat threads are excluded — they have their own
    // groups below.
    const rank = (t: Thread): number => {
      const l = live[t.id];
      if (l?.held === true) return 0;
      if (isThreadWorking(live, t)) return 1;
      if (t.archived_at) return 3;
      return 2;
    };
    const threadRows: Extract<PaletteItem, { kind: "thread" }>[] = [];
    for (const p of projects) {
      for (const t of threads[p.id] ?? []) {
        if (t.kind === "tomte" || t.kind === "chat") continue;
        if (
          !queryMatches(
            query,
            `${threadDisplayTitle(t)} ${t.title} ${projectDisplayName(p)}`,
          )
        ) {
          continue;
        }
        threadRows.push({
          kind: "thread",
          project: p,
          thread: t,
          live: isThreadWorking(live, t),
          held: live[t.id]?.held === true,
        });
      }
    }
    threadRows.sort((a, b) => {
      const d = rank(a.thread) - rank(b.thread);
      if (d !== 0) return d;
      return b.thread.created_at.localeCompare(a.thread.created_at);
    });
    rows.push(...threadRows);
    for (const c of chats) {
      if (!queryMatches(query, `${c.title} chat`)) continue;
      rows.push({ kind: "chat", chat: c, live: isThreadWorking(live, c) });
    }
    const projectNames = new Map(
      projects.map((p) => [p.id, projectDisplayName(p)]),
    );
    const tomteRows: Extract<PaletteItem, { kind: "tomte" }>[] = [];
    for (const t of tomtes) {
      const where =
        t.project_ids && t.project_ids.length > 0
          ? ` · ${t.project_ids
              .map((pid) => projectNames.get(pid) ?? pid)
              .join(", ")}`
          : "";
      if (!queryMatches(query, `${t.name} ${t.role} tomte${where}`)) {
        continue;
      }
      tomteRows.push({
        kind: "tomte",
        tomte: t,
        subtitle: `${t.role || "Tomte"}${where}`,
      });
    }
    tomteRows.sort((a, b) => a.tomte.name.localeCompare(b.tomte.name));
    rows.push(...tomteRows);
    // Append server-side full-text message search hits (P19 / D49), skipping
    // threads and chats already listed above.
    const seenTitleThreads = new Set(
      rows
        .filter(
          (r): r is Extract<PaletteItem, { kind: "thread" }> => r.kind === "thread",
        )
        .map((r) => r.thread.id),
    );
    const seenChatIds = new Set(
      rows
        .filter((r): r is Extract<PaletteItem, { kind: "chat" }> => r.kind === "chat")
        .map((r) => r.chat.id),
    );
    for (const hit of searchHits) {
      if (
        hit.match_kind === "title" &&
        (seenTitleThreads.has(hit.thread_id) || seenChatIds.has(hit.thread_id))
      ) {
        continue;
      }
      rows.push({
        kind: "search",
        hit,
        projectName: projectNames.get(hit.project_id) ?? hit.project_id,
      });
    }
    return rows;
  }, [query, projects, threads, live, chats, tomtes, searchHits]);

  useEffect(() => {
    setCursor(0);
  }, [query]);
  useEffect(() => {
    const el = listRef.current?.querySelector<HTMLElement>(
      `[data-palette-index="${cursor}"]`,
    );
    el?.scrollIntoView({ block: "nearest" });
  }, [cursor]);

  const choose = (it: PaletteItem | undefined): void => {
    if (it === undefined) return;
    if (it.kind === "action") {
      onClose();
      onAction?.(it.action.id);
      return;
    }
    if (it.kind === "thread") {
      onPick(it.project.id, it.thread.id);
      return;
    }
    if (it.kind === "search") {
      onPick(it.hit.project_id, it.hit.thread_id);
      return;
    }
    // Chat and Tomte rows jump via the shell's own handlers; the palette just
    // closes and hands the id over.
    onClose();
    onAction?.(
      it.kind === "chat" ? `open-chat:${it.chat.id}` : `open-tomte:${it.tomte.id}`,
    );
  };

  return (
    <div
      className="dialog-backdrop palette-backdrop"
      onMouseDown={(ev) => {
        if (ev.target === ev.currentTarget) onClose();
      }}
    >
      <div className="palette" role="dialog" aria-label="command bar" data-palette>
        <div className="palette-search">
          <SearchIcon />
          <input
            autoFocus
            className="palette-input"
            placeholder="Search or run a command…"
            value={query}
            data-palette-input
            onChange={(ev) => setQuery(ev.target.value)}
            onKeyDown={(ev) => {
              if (ev.key === "ArrowDown") {
                ev.preventDefault();
                setCursor((c) => Math.min(items.length - 1, c + 1));
              } else if (ev.key === "ArrowUp") {
                ev.preventDefault();
                setCursor((c) => Math.max(0, c - 1));
              } else if (ev.key === "Enter") {
                ev.preventDefault();
                choose(items[cursor]);
              } else if (ev.key === "Escape") {
                ev.preventDefault();
                onClose();
              }
            }}
          />
          <kbd>esc</kbd>
        </div>
        <div className="palette-list" ref={listRef} role="listbox">
          {items.length === 0 && <div className="palette-empty">No matches</div>}
          {items.map((it, i) => {
            const key =
              it.kind === "action"
                ? `action-${it.action.id}`
                : it.kind === "thread"
                  ? it.thread.id
                  : it.kind === "chat"
                    ? `chat-${it.chat.id}`
                    : it.kind === "tomte"
                      ? `tomte-${it.tomte.id}`
                      : `search-${it.hit.thread_id}-${it.hit.message_id ?? "t"}`;
            const active = i === cursor;
            let body: ReactNode;
            if (it.kind === "action") {
              body = (
                <>
                  <span className="palette-icon" aria-hidden>
                    <PaletteActionIcon actionId={it.action.id} />
                  </span>
                  <span className="palette-title">{it.action.label}</span>
                  <span className="palette-kind">run</span>
                </>
              );
            } else if (it.kind === "thread") {
              body = (
                <>
                  <span
                    className={"dot" + (it.live ? " dot-live" : " dot-idle")}
                    aria-hidden
                  />
                  <span className="palette-title">
                    {threadDisplayTitle(it.thread)}
                  </span>
                  {it.held && <span className="pill pill-stopping">held</span>}
                  {it.thread.archived_at && <span className="chip">archived</span>}
                  <span className="palette-project">
                    {projectDisplayName(it.project)}
                  </span>
                </>
              );
            } else if (it.kind === "chat") {
              body = (
                <>
                  <span
                    className={"dot" + (it.live ? " dot-live" : " dot-idle")}
                    aria-hidden
                  />
                  <span className="palette-title">{it.chat.title || "Chat"}</span>
                  {it.chat.archived_at && <span className="chip">archived</span>}
                  <span className="palette-project">chat</span>
                </>
              );
            } else if (it.kind === "tomte") {
              body = (
                <>
                  <span className="palette-icon" aria-hidden>
                    <TomteIcon />
                  </span>
                  <span className="palette-title">{it.tomte.name}</span>
                  <span className="palette-project">{it.subtitle}</span>
                </>
              );
            } else {
              body = (
                <div className="palette-row-head">
                  <span className="chip">{it.hit.role || it.hit.match_kind}</span>
                  <span className="palette-title">{it.hit.thread_title}</span>
                  {it.hit.archived && <span className="chip">archived</span>}
                  <span className="palette-project">{it.projectName}</span>
                </div>
              );
            }
            return (
              <button
                type="button"
                key={key}
                role="option"
                aria-selected={active}
                className={
                  "palette-row" +
                  (it.kind === "search" ? " palette-row-search" : "") +
                  (active ? " active" : "")
                }
                data-palette-index={i}
                data-palette-kind={it.kind}
                data-palette-action={it.kind === "action" ? it.action.id : undefined}
                data-palette-search-hit={
                  it.kind === "search" ? it.hit.thread_id : undefined
                }
                onMouseMove={() => setCursor(i)}
                onClick={() => choose(it)}
              >
                {it.kind === "search" ? (
                  <>
                    {body}
                    <div className="palette-snippet">{it.hit.snippet}</div>
                  </>
                ) : (
                  body
                )}
              </button>
            );
          })}
        </div>
      </div>
    </div>
  );
}

export default ThreadPalette;

// Glyph marks for the verb rows (exported for tests and reuse).
export const PALETTE_GLYPHS = {
  ActivitySidebarIcon,
  BranchIcon,
  ChatBubbleIcon,
  GearIcon,
  MoonIcon,
  PlusCircleIcon,
  PlusIcon,
  SparkIcon,
  TomteIcon,
};
