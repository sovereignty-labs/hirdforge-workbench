export type WorkbenchMode = "projects" | "chat" | "design" | "tomte";

export interface WorkbenchModeDef {
  id: WorkbenchMode;
  label: string;
  shortcut: string;
  digit: string;
}

export const WORKBENCH_MODES: readonly WorkbenchModeDef[] = [
  { id: "projects", label: "Projects", shortcut: "Alt+1", digit: "1" },
  { id: "chat", label: "Chat", shortcut: "Alt+2", digit: "2" },
  { id: "design", label: "Design", shortcut: "Alt+3", digit: "3" },
  { id: "tomte", label: "Tomtes", shortcut: "Alt+4", digit: "4" },
];

export const MODE_STORAGE_KEY = "wb.mode";

const VALID_MODES = new Set<string>(WORKBENCH_MODES.map((m) => m.id));

export function isWorkbenchMode(value: unknown): value is WorkbenchMode {
  return typeof value === "string" && VALID_MODES.has(value);
}

export function loadSavedMode(): WorkbenchMode {
  try {
    const raw = localStorage.getItem(MODE_STORAGE_KEY);
    if (isWorkbenchMode(raw)) return raw;
    return "projects";
  } catch {
    return "projects";
  }
}

export function saveMode(mode: WorkbenchMode): void {
  try {
    localStorage.setItem(MODE_STORAGE_KEY, mode);
  } catch {
    // storage unavailable
  }
}

export interface ParsedHashRoute {
  mode: WorkbenchMode | null;
  settings: boolean;
  threadId: string | null;
  tomteId: string | null;
  artifactId: string | null;
}

const EMPTY_ROUTE: ParsedHashRoute = {
  mode: null,
  settings: false,
  threadId: null,
  tomteId: null,
  artifactId: null,
};

function decodeSegment(seg: string): string {
  try {
    return decodeURIComponent(seg);
  } catch {
    return seg;
  }
}

export function parseModeHash(hash: string): ParsedHashRoute {
  const trimmed = (hash ?? "").trim();
  if (!trimmed || trimmed === "#") {
    return { ...EMPTY_ROUTE };
  }

  const withoutHash = trimmed.startsWith("#") ? trimmed.slice(1) : trimmed;
  if (!withoutHash) {
    return { ...EMPTY_ROUTE };
  }

  const qIdx = withoutHash.indexOf("?");
  const pathPart = qIdx >= 0 ? withoutHash.slice(0, qIdx) : withoutHash;
  const segments = pathPart.split("/").filter((s) => s.length > 0);
  if (segments.length === 0) {
    return { ...EMPTY_ROUTE };
  }

  const head = segments[0];

  if (head === "mode") {
    if (segments[1] && isWorkbenchMode(segments[1])) {
      return parseModeHash("#" + segments.slice(1).join("/"));
    }
    return { ...EMPTY_ROUTE };
  }

  if (head === "settings") {
    return {
      mode: null,
      settings: true,
      threadId: null,
      tomteId: null,
      artifactId: null,
    };
  }

  if (head === "thread") {
    const threadId = segments[1] ? decodeSegment(segments[1]) : null;
    return {
      mode: "projects",
      settings: false,
      threadId,
      tomteId: null,
      artifactId: null,
    };
  }

  if (head === "projects") {
    const threadId =
      segments[1] === "thread" && segments[2] ? decodeSegment(segments[2]) : null;
    return {
      mode: "projects",
      settings: false,
      threadId,
      tomteId: null,
      artifactId: null,
    };
  }

  if (head === "chat") {
    const threadId = segments[1] ? decodeSegment(segments[1]) : null;
    return {
      mode: "chat",
      settings: false,
      threadId,
      tomteId: null,
      artifactId: null,
    };
  }

  if (head === "design") {
    let threadId: string | null = null;
    let artifactId: string | null = null;
    if (segments[1] === "thread" && segments[2]) {
      threadId = decodeSegment(segments[2]);
      if (segments[3] === "artifact" && segments[4]) {
        artifactId = decodeSegment(segments[4]);
      }
    } else if (segments[1] === "artifact" && segments[2]) {
      artifactId = decodeSegment(segments[2]);
    }
    return {
      mode: "design",
      settings: false,
      threadId,
      tomteId: null,
      artifactId,
    };
  }

  if (head === "tomte") {
    const tomteId = segments[1] ? decodeSegment(segments[1]) : null;
    return {
      mode: "tomte",
      settings: false,
      threadId: null,
      tomteId,
      artifactId: null,
    };
  }

  return { ...EMPTY_ROUTE };
}

export function buildModeHash(
  mode: WorkbenchMode,
  opts?: {
    threadId?: string | null;
    tomteId?: string | null;
    artifactId?: string | null;
  },
): string {
  const threadId = opts?.threadId?.trim() ? opts.threadId.trim() : null;
  const tomteId = opts?.tomteId?.trim() ? opts.tomteId.trim() : null;
  const artifactId = opts?.artifactId?.trim() ? opts.artifactId.trim() : null;

  switch (mode) {
    case "projects":
      return threadId ? `#thread/${encodeURIComponent(threadId)}` : "#projects";
    case "chat":
      return threadId ? `#chat/${encodeURIComponent(threadId)}` : "#chat";
    case "design":
      if (threadId && artifactId) {
        return `#design/thread/${encodeURIComponent(threadId)}/artifact/${encodeURIComponent(artifactId)}`;
      }
      if (threadId) {
        return `#design/thread/${encodeURIComponent(threadId)}`;
      }
      return "#design";
    case "tomte":
      return tomteId ? `#tomte/${encodeURIComponent(tomteId)}` : "#tomte";
  }
}

export function modeForAltKey(ev: {
  altKey: boolean;
  ctrlKey?: boolean;
  metaKey?: boolean;
  shiftKey?: boolean;
  key: string;
  code?: string;
}): WorkbenchMode | null {
  if (!ev.altKey || ev.ctrlKey || ev.metaKey) {
    return null;
  }
  const digit =
    ev.code && /^Digit([1-4])$/.test(ev.code)
      ? ev.code.slice("Digit".length)
      : ev.key;

  const found = WORKBENCH_MODES.find((m) => m.digit === digit);
  return found ? found.id : null;
}

// A finished tomte_* lifecycle tool call (from the native loop, or bridged to a
// plugin harness under an "mcp__workbench__"-style prefix) changed the Tomte
// list out from under the operator: the app refreshes it at tool_end instead of
// waiting for a poll. Read-only tomte_list / tomte_get do not match.
const TOMTE_MUTATING_TOOL_RE =
  /(?:^|[_./:-])tomte_(?:create|update|delete|pause|wake|run)$/;

export function isTomteMutatingTool(name: unknown): boolean {
  return typeof name === "string" && TOMTE_MUTATING_TOOL_RE.test(name);
}
