import type * as React from "react";
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  api,
  type HarnessInfo,
  type HarnessModel,
  type InferenceEndpoint,
  type MessageAttachment,
  type MessageView,
  type Project,
  type Thread,
  type VisualArtifact,
} from "./api";
import {
  fetchHarnessModels,
  getCachedHarnessModels,
  harnessDefaultModelLabel,
  harnessName,
  harnessUsesEndpoint,
  projectDisplayName,
} from "./appShared";
import type { ToolLine } from "./liveState";
import { useThreadLiveStatus, useThreadTranscript } from "./liveStore";
import { Markdown } from "./markdown";
import type {
  ChatThread,
  PromoteThreadRequest,
  PromoteThreadResponse,
} from "./modesApi";
import { effectiveTheme } from "./theme";
import "./chat.css";
import { clearDraft, loadDraft, saveDraft } from "./draftStorage";
import { ComposerShell, composerSendHint, shouldSubmitOnKeyDown } from "./ComposerShell";
import { resolveEnterAction, resolveVoiceSendMode } from "./sendMode";
import { subscribePreferences } from "./preferences";
import { PlanList, ThoughtFold, ToolFold, WakeFold } from "./ToolLines";
import { AssistantReplyText } from "./assistantClamp";
import { detectWake } from "./wakeFold";
import { VoiceControls } from "./VoiceControls";
import { type VoiceOption } from "./voiceApi";
import {
  ArrowDownIcon,
  ArrowUpIcon,
  BranchIcon,
  CheckIcon,
  ChevronIcon,
  CloseIcon,
  CopyButton,
  MenuIcon,
  PaperclipIcon,
  PlusIcon,
  SearchIcon,
  StopIcon,
  TrashIcon,
  formatElapsed,
  useNow,
} from "./ui";

// ---------------------------------------------------------------------------
// Inline icons (16-unit stroke grid matching ui.tsx)
// ---------------------------------------------------------------------------

function PinIcon({ filled = false }: { filled?: boolean }) {
  return (
    <svg
      viewBox="0 0 16 16"
      width="13"
      height="13"
      fill={filled ? "currentColor" : "none"}
      stroke="currentColor"
      strokeWidth="1.3"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M5.4 2.5h5.2l-.9 4 2.1 2.1v1.1H8.7v3.8L8 14.2l-.7-.7V9.7H4.2V8.6l2.1-2.1z" />
    </svg>
  );
}

function PencilIcon() {
  return (
    <svg
      viewBox="0 0 16 16"
      width="13"
      height="13"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.3"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M11.2 2.4a1.4 1.4 0 0 1 2 2L5.4 12.2l-2.9.8.8-2.9z" />
    </svg>
  );
}

function DownloadIcon() {
  return (
    <svg
      viewBox="0 0 16 16"
      width="13"
      height="13"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.3"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M8 2.6v7.2M5.2 7.2 8 10l2.8-2.8M2.8 12.8h10.4" />
    </svg>
  );
}

function ArchiveIcon() {
  return (
    <svg
      viewBox="0 0 16 16"
      width="13"
      height="13"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.3"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M2.6 4.4h10.8v2.4H2.6zM4 6.8v6.6h8V6.8M6.6 9.4h2.8" />
    </svg>
  );
}

function GearIcon() {
  return (
    <svg
      viewBox="0 0 16 16"
      width="13"
      height="13"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.3"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <circle cx="8" cy="8" r="2.1" />
      <path d="M8 1.8v1.7M8 12.5v1.7M2.4 8h1.7M11.9 8h1.7M4 4l1.2 1.2M10.8 10.8 12 12M12 4l-1.2 1.2M5.2 10.8 4 12" />
    </svg>
  );
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

function shortModelLabel(model: string): string {
  const m = model.trim();
  if (m === "") return "";
  const slash = m.indexOf("/");
  const tail = slash > 0 && slash < m.length - 1 ? m.slice(slash + 1) : m;
  return tail.length > 18 ? tail.slice(0, 17) + "…" : tail;
}

/**
 * P2 #09: raw internal thread ids ("t_…") never surface in the header.
 * Forked chats show the parent's human title — or a neutral fallback — with
 * the id kept in the tooltip only for people who genuinely need it.
 */
export function lineageLabel(
  lineageId: string | null,
  titles: ReadonlyMap<string, string>,
): string {
  if (lineageId === null || lineageId === "") return "Forked conversation";
  const parentTitle = titles.get(lineageId)?.trim() ?? "";
  return parentTitle !== "" ? `Forked from ${parentTitle}` : "Forked conversation";
}

/**
 * P2 #10: promotion seeds carry the clean conversation context only (the server
 * prepends the single human-readable `Promoted from chat "<title>"` lineage
 * header, so the client never duplicates provenance or emits `t_…` ids).
 */
export function promoteSeedBrief(seed: string): string {
  return seed.trim();
}

function isTodayChat(iso: string): boolean {
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return false;
  const now = new Date();
  if (now.getTime() - ts < 24 * 60 * 60 * 1000 && ts <= now.getTime() + 60_000) {
    return true;
  }
  const d = new Date(ts);
  return (
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate()
  );
}

function formatMessageTime(iso: string): string {
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return "";
  return new Date(ts).toLocaleTimeString([], {
    hour: "2-digit",
    minute: "2-digit",
  });
}

function buildConversationMarkdown(
  chat: ChatThread,
  messages: MessageView[],
  model: string,
): string {
  const title = chat.title.trim() || "Untitled chat";
  const lines: string[] = [
    `# ${title}`,
    "",
    `- Thread: \`${chat.id}\``,
    `- Model: \`${model || "default"}\``,
    `- Exported: ${new Date().toISOString()}`,
    "",
    "---",
    "",
  ];
  for (const m of messages) {
    const roleLabel = m.role === "user" ? "User" : "Assistant";
    const ts = m.created_at ? ` · ${new Date(m.created_at).toISOString()}` : "";
    lines.push(`## ${roleLabel}${ts}`, "");
    if (m.text.trim() !== "") {
      lines.push(m.text, "");
    }
    if (m.attachments && m.attachments.length > 0) {
      lines.push(
        `Attachments: ${m.attachments.map((a) => `\`${a.name}\``).join(", ")}`,
        "",
      );
    }
  }
  return lines.join("\n");
}

function buildBriefSeed(messages: MessageView[]): string {
  const recent = messages.slice(-6);
  if (recent.length === 0) return "";
  const lines: string[] = [];
  let total = 0;
  for (const m of recent) {
    const role = m.role === "user" ? "User" : "Assistant";
    const body = m.text.trim();
    if (!body) continue;
    const clipped = body.length > 500 ? body.slice(0, 497) + "…" : body;
    const entry = `${role}: ${clipped}`;
    if (total + entry.length > 1800 && lines.length > 0) break;
    lines.push(entry);
    total += entry.length;
  }
  return lines.join("\n\n");
}

function excerptText(text: string, maxLen = 200): string {
  const clean = text.replace(/\s+/g, " ").trim();
  if (clean.length <= maxLen) return clean;
  return clean.slice(0, maxLen - 1) + "…";
}

function tryParseRecord(raw: string): Record<string, unknown> | null {
  const trimmed = raw.trim();
  if (!trimmed.startsWith("{")) return null;
  try {
    const parsed: unknown = JSON.parse(trimmed);
    if (parsed !== null && typeof parsed === "object" && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>;
    }
  } catch {
    return null;
  }
  return null;
}

function extractStringField(
  obj: Record<string, unknown> | null,
  raw: string,
  keys: string[],
): string {
  for (const k of keys) {
    if (obj && typeof obj[k] === "string" && (obj[k] as string).trim() !== "") {
      return (obj[k] as string).trim();
    }
    const m = raw.match(new RegExp(`"${k}"\\s*:\\s*"((?:[^"\\\\]|\\\\.)*)`));
    if (m && m[1].trim() !== "") {
      return m[1]
        .replace(/\\n/g, "\n")
        .replace(/\\"/g, '"')
        .replace(/\\\\/g, "\\")
        .trim();
    }
  }
  return "";
}

function isPromoteToolName(toolName: string): boolean {
  const t = toolName.trim();
  return (
    t === "promote_to_project" ||
    t.endsWith(":promote_to_project") ||
    t.endsWith("__promote_to_project")
  );
}

interface PromoteCardItem {
  key: string;
  targetThreadId: string | null;
  targetProjectId: string;
  targetProjectName: string;
  projectPath: string;
  targetTitle: string;
  branch: string;
  brief: string;
  response: PromoteThreadResponse | null;
  pending: boolean;
}

function toPromoteResponse(
  raw: Record<string, unknown>,
  fallbackChatId: string,
): PromoteThreadResponse | null {
  const targetThreadId =
    typeof raw.target_thread_id === "string" ? raw.target_thread_id.trim() : "";
  if (!targetThreadId) return null;
  const targetProjectId =
    typeof raw.target_project_id === "string" ? raw.target_project_id.trim() : "";
  const targetProjectName =
    typeof raw.target_project_name === "string" ? raw.target_project_name.trim() : "";
  const targetTitle =
    typeof raw.target_title === "string" ? raw.target_title.trim() : "";
  const branch = typeof raw.branch === "string" ? raw.branch.trim() : "";
  const brief = typeof raw.brief === "string" ? raw.brief : "";
  const sourceThreadId =
    typeof raw.source_thread_id === "string"
      ? raw.source_thread_id
      : fallbackChatId;
  const urlHash =
    typeof raw.url_hash === "string" && raw.url_hash
      ? raw.url_hash
      : `#thread/${encodeURIComponent(targetThreadId)}`;
  const threadObj =
    raw.thread && typeof raw.thread === "object"
      ? (raw.thread as Thread)
      : ({
          id: targetThreadId,
          project_id: targetProjectId,
          title: targetTitle || "Promoted thread",
          branch,
          base_branch: "",
          worktree_path: "",
          session: null,
          created_at: new Date().toISOString(),
        } satisfies Thread);

  return {
    source_thread_id: sourceThreadId,
    target_thread_id: targetThreadId,
    target_project_id: targetProjectId,
    target_project_name: targetProjectName || "Project",
    target_title: targetTitle || threadObj.title || "Promoted thread",
    branch,
    brief,
    url_hash: urlHash,
    thread: threadObj,
  };
}

function resolveProjectName(
  projects: Project[],
  projectId: string,
  explicitName: string,
  projectPath: string,
): string {
  if (explicitName) return explicitName;
  if (projectId) {
    const match = projects.find((p) => p.id === projectId);
    if (match) return projectDisplayName(match);
  }
  if (projectPath) {
    const segs = projectPath.split("/").filter(Boolean);
    if (segs.length > 0) return segs[segs.length - 1];
    return projectPath;
  }
  return "Target project";
}

function collectPromoteCards(
  chat: ChatThread,
  tools: ToolLine[],
  messages: MessageView[],
  projects: Project[],
  completed: PromoteThreadResponse | null,
): PromoteCardItem[] {
  const cards: PromoteCardItem[] = [];
  const seenKeys = new Set<string>();

  const pushCard = (item: PromoteCardItem): void => {
    const dedupeKey = item.targetThreadId
      ? `tid:${item.targetThreadId}`
      : `prop:${item.targetProjectId}:${item.projectPath}:${item.targetTitle}:${item.branch}`;
    if (seenKeys.has(dedupeKey)) return;
    seenKeys.add(dedupeKey);
    cards.push(item);
  };

  if (completed && completed.source_thread_id === chat.id) {
    pushCard({
      key: `done:${completed.target_thread_id}`,
      targetThreadId: completed.target_thread_id,
      targetProjectId: completed.target_project_id,
      targetProjectName: resolveProjectName(
        projects,
        completed.target_project_id,
        completed.target_project_name,
        "",
      ),
      projectPath: "",
      targetTitle: completed.target_title || chat.title,
      branch: completed.branch,
      brief: completed.brief,
      response: completed,
      pending: false,
    });
  }

  for (const t of tools) {
    if (!isPromoteToolName(t.tool)) continue;
    const argsObj = tryParseRecord(t.args_excerpt);
    const summaryText = t.end?.evidence?.summary ?? "";
    const summaryObj = tryParseRecord(summaryText);
    const resp = summaryObj ? toPromoteResponse(summaryObj, chat.id) : null;

    if (resp) {
      pushCard({
        key: `tool:${t.call_id}`,
        targetThreadId: resp.target_thread_id,
        targetProjectId: resp.target_project_id,
        targetProjectName: resolveProjectName(
          projects,
          resp.target_project_id,
          resp.target_project_name,
          "",
        ),
        projectPath: "",
        targetTitle: resp.target_title,
        branch: resp.branch,
        brief: resp.brief,
        response: resp,
        pending: false,
      });
      continue;
    }

    const projectId = extractStringField(argsObj, t.args_excerpt, ["project_id"]);
    const projectPath = extractStringField(argsObj, t.args_excerpt, ["project_path"]);
    const projectName = extractStringField(argsObj, t.args_excerpt, [
      "project_name",
      "target_project_name",
    ]);
    const title =
      extractStringField(argsObj, t.args_excerpt, ["title", "target_title"]) ||
      chat.title ||
      "Promoted thread";
    const branch = extractStringField(argsObj, t.args_excerpt, ["branch"]);
    const brief =
      extractStringField(argsObj, t.args_excerpt, ["brief"]) ||
      (t.end?.evidence?.summary ?? "");

    pushCard({
      key: `tool:${t.call_id}`,
      targetThreadId: null,
      targetProjectId: projectId,
      targetProjectName: resolveProjectName(
        projects,
        projectId,
        projectName,
        projectPath,
      ),
      projectPath,
      targetTitle: title,
      branch,
      brief,
      response: null,
      pending: t.end === undefined,
    });
  }

  for (const m of messages) {
    if (m.role !== "assistant") continue;
    const fenceRegex = /```(?:json)?\s*([\s\S]*?)```/gi;
    let match: RegExpExecArray | null;
    while ((match = fenceRegex.exec(m.text)) !== null) {
      const obj = tryParseRecord(match[1]);
      if (!obj) continue;
      const isPromotePayload =
        obj.tool === "promote_to_project" ||
        typeof obj.target_thread_id === "string" ||
        (obj.promote_to_project !== undefined && obj.promote_to_project !== null);
      if (!isPromotePayload) continue;
      const nested =
        obj.promote_to_project &&
        typeof obj.promote_to_project === "object" &&
        !Array.isArray(obj.promote_to_project)
          ? (obj.promote_to_project as Record<string, unknown>)
          : obj.args && typeof obj.args === "object" && !Array.isArray(obj.args)
            ? (obj.args as Record<string, unknown>)
            : obj;
      const resp = toPromoteResponse(nested, chat.id) ?? toPromoteResponse(obj, chat.id);
      if (resp) {
        pushCard({
          key: `msg:${m.id}:${resp.target_thread_id}`,
          targetThreadId: resp.target_thread_id,
          targetProjectId: resp.target_project_id,
          targetProjectName: resolveProjectName(
            projects,
            resp.target_project_id,
            resp.target_project_name,
            "",
          ),
          projectPath: "",
          targetTitle: resp.target_title,
          branch: resp.branch,
          brief: resp.brief,
          response: resp,
          pending: false,
        });
      } else {
        const projectId =
          typeof nested.project_id === "string" ? nested.project_id : "";
        const projectPath =
          typeof nested.project_path === "string" ? nested.project_path : "";
        const projectName =
          typeof nested.project_name === "string"
            ? nested.project_name
            : typeof nested.target_project_name === "string"
              ? nested.target_project_name
              : "";
        const title =
          typeof nested.title === "string"
            ? nested.title
            : typeof nested.target_title === "string"
              ? nested.target_title
              : chat.title || "Promoted thread";
        const branch = typeof nested.branch === "string" ? nested.branch : "";
        const brief = typeof nested.brief === "string" ? nested.brief : "";
        pushCard({
          key: `msg:${m.id}:${cards.length}`,
          targetThreadId: null,
          targetProjectId: projectId,
          targetProjectName: resolveProjectName(
            projects,
            projectId,
            projectName,
            projectPath,
          ),
          projectPath,
          targetTitle: title,
          branch,
          brief,
          response: null,
          pending: false,
        });
      }
    }
  }

  return cards;
}

// ---------------------------------------------------------------------------
// ChatSidebar
// ---------------------------------------------------------------------------

export interface ChatSidebarProps {
  chats: ChatThread[];
  selectedChatId: string | null;
  liveThreadIds: ReadonlySet<string>;
  onSelectChat: (chatId: string) => void;
  onNewChat: () => void;
  onTogglePin: (chatId: string, nextPinned: boolean) => void;
  /** P2 #08: archive a chat (POST /api/v1/threads/{id}/archive via the rail). */
  onArchiveChat?: (chatId: string) => void;
  onDeleteChat: (chatId: string) => void;
  creating?: boolean;
}

export function ChatSidebar({
  chats,
  selectedChatId,
  liveThreadIds,
  onSelectChat,
  onNewChat,
  onTogglePin,
  onArchiveChat,
  onDeleteChat,
  creating = false,
}: ChatSidebarProps) {
  const [query, setQuery] = useState("");
  const [armedDeleteId, setArmedDeleteId] = useState<string | null>(null);

  useEffect(() => {
    if (armedDeleteId === null) return;
    const timer = window.setTimeout(() => setArmedDeleteId(null), 4000);
    return () => window.clearTimeout(timer);
  }, [armedDeleteId]);

  const { pinned, today, earlier } = useMemo(() => {
    const q = query.trim().toLowerCase();
    const filtered = chats.filter((c) => {
      if (q === "") return true;
      const title = (c.title || "").toLowerCase();
      const model = (c.model_override || c.session?.model || "").toLowerCase();
      const harness = (c.harness_id || "").toLowerCase();
      return title.includes(q) || model.includes(q) || harness.includes(q);
    });

    const sorted = [...filtered].sort((a, b) => {
      const ta = Date.parse(a.created_at);
      const tb = Date.parse(b.created_at);
      if (!Number.isNaN(ta) && !Number.isNaN(tb) && tb !== ta) {
        return tb - ta;
      }
      return a.id.localeCompare(b.id);
    });

    const p: ChatThread[] = [];
    const t: ChatThread[] = [];
    const e: ChatThread[] = [];

    for (const c of sorted) {
      if (c.pinned) {
        p.push(c);
      } else if (isTodayChat(c.created_at)) {
        t.push(c);
      } else {
        e.push(c);
      }
    }
    return { pinned: p, today: t, earlier: e };
  }, [chats, query]);

  const renderGroup = (label: string, items: ChatThread[]) => {
    if (items.length === 0) return null;
    return (
      <div className="chat-group" key={label} role="group" aria-label={label}>
        <div className="label chat-group-label">{label}</div>
        {items.map((c) => {
          const isSelected = c.id === selectedChatId;
          const isLive = liveThreadIds.has(c.id);
          const isArmed = armedDeleteId === c.id;
          const modelRaw = c.model_override || c.session?.model || "";
          const modelBadge = shortModelLabel(modelRaw);
          const displayTitle = c.title?.trim() || "Untitled chat";

          return (
            <div
              key={c.id}
              className={
                "chat-row" +
                (isSelected ? " selected" : "") +
                (isArmed ? " armed" : "")
              }
              data-chat-row={c.id}
            >
              <button
                type="button"
                className="chat-row-main"
                aria-current={isSelected ? "page" : undefined}
                title={displayTitle}
                onClick={() => onSelectChat(c.id)}
              >
                <span className="chat-row-dot">
                  {isLive ? (
                    <span className="dot dot-live" aria-label="Running" />
                  ) : c.pinned ? (
                    <span className="chat-row-pin-mark" aria-hidden="true">
                      <PinIcon filled />
                    </span>
                  ) : (
                    <span className="dot dot-idle" aria-hidden="true" />
                  )}
                </span>
                <span className="chat-row-title">{displayTitle}</span>
              </button>

              {modelBadge !== "" && (
                <span className="chat-row-model mono" title={modelRaw}>
                  {modelBadge}
                </span>
              )}

              <div className="chat-row-actions">
                <button
                  type="button"
                  className={"chat-row-act" + (c.pinned ? " active" : "")}
                  data-chat-pin={c.id}
                  aria-label={c.pinned ? `Unpin ${displayTitle}` : `Pin ${displayTitle}`}
                  aria-pressed={Boolean(c.pinned)}
                  title={c.pinned ? "Unpin" : "Pin"}
                  onMouseDown={(ev) => ev.stopPropagation()}
                  onClick={(ev) => {
                    ev.stopPropagation();
                    onTogglePin(c.id, !c.pinned);
                  }}
                >
                  <PinIcon filled={Boolean(c.pinned)} />
                </button>
                {onArchiveChat && (
                  <button
                    type="button"
                    className="chat-row-act"
                    data-chat-archive={c.id}
                    aria-label={`Archive ${displayTitle}`}
                    title="Archive"
                    onMouseDown={(ev) => ev.stopPropagation()}
                    onClick={(ev) => {
                      ev.stopPropagation();
                      onArchiveChat(c.id);
                    }}
                  >
                    <ArchiveIcon />
                  </button>
                )}
                <button
                  type="button"
                  className={"chat-row-act" + (isArmed ? " confirm" : "")}
                  data-chat-delete={c.id}
                  data-armed={isArmed ? "true" : undefined}
                  aria-label={
                    isArmed
                      ? `Confirm delete ${displayTitle}`
                      : `Delete ${displayTitle}`
                  }
                  title={isArmed ? "Click again to delete" : "Delete"}
                  onMouseDown={(ev) => ev.stopPropagation()}
                  onBlur={() => {
                    if (isArmed) setArmedDeleteId(null);
                  }}
                  onKeyDown={(ev) => {
                    if (ev.key === "Escape" && isArmed) {
                      ev.stopPropagation();
                      setArmedDeleteId(null);
                    }
                  }}
                  onClick={(ev) => {
                    ev.stopPropagation();
                    if (isArmed) {
                      setArmedDeleteId(null);
                      onDeleteChat(c.id);
                    } else {
                      setArmedDeleteId(c.id);
                    }
                  }}
                >
                  {isArmed ? <CheckIcon /> : <TrashIcon />}
                </button>
              </div>
            </div>
          );
        })}
      </div>
    );
  };

  const hasResults = pinned.length > 0 || today.length > 0 || earlier.length > 0;

  return (
    <div className="chat-sidebar" data-chat-sidebar>
      <div className="chat-sidebar-top">
        <button
          type="button"
          className="new-thread-btn chat-new-btn"
          data-new-chat
          disabled={creating}
          onClick={onNewChat}
        >
          <PlusIcon />
          <span>{creating ? "Creating…" : "New chat"}</span>
        </button>

        <div className="chat-search-wrap">
          <span className="chat-search-icon" aria-hidden="true">
            <SearchIcon />
          </span>
          <input
            type="text"
            className="input chat-search-input"
            data-chat-search
            placeholder="Filter chats…"
            aria-label="Filter chats"
            value={query}
            onChange={(ev) => setQuery(ev.target.value)}
            onKeyDown={(ev) => {
              if (ev.key === "Escape" && query !== "") {
                ev.stopPropagation();
                setQuery("");
              }
            }}
          />
          {query !== "" && (
            <button
              type="button"
              className="chat-search-clear"
              aria-label="Clear chat search"
              onClick={() => setQuery("")}
            >
              <CloseIcon />
            </button>
          )}
        </div>
      </div>

      <div className="chat-groups">
        {renderGroup("Pinned", pinned)}
        {renderGroup("Today", today)}
        {renderGroup("Earlier", earlier)}
        {!hasResults && (
          <div className="chat-sidebar-empty">
            {query.trim() !== ""
              ? "No matching chats."
              : "No standalone chats yet."}
          </div>
        )}
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Visual Artifact Card (lightweight sandboxed renderer for Chat)
// ---------------------------------------------------------------------------

function ChatArtifactCard({ artifact }: { artifact: VisualArtifact }) {
  const [html, setHtml] = useState<string | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const iframeRef = useRef<HTMLIFrameElement | null>(null);

  useEffect(() => {
    let cancelled = false;
    setErr(null);
    api
      .getArtifactHtml(artifact.thread_id, artifact.id)
      .then((doc) => {
        if (!cancelled) setHtml(doc);
      })
      .catch((e) => {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      });
    return () => {
      cancelled = true;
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
    return () => obs.disconnect();
  }, [syncTheme]);

  return (
    <div className="chat-artifact-card" data-visual-artifact={artifact.id}>
      <div className="chat-artifact-bar">
        <span className="chat-artifact-title" title={artifact.title}>
          {artifact.title}
        </span>
      </div>
      {err !== null ? (
        <div className="banner" role="alert">
          <span className="banner-text">
            Failed to load visual artifact: {err}
          </span>
        </div>
      ) : html === null ? (
        <div className="meta" style={{ padding: "10px 12px" }}>
          loading visual…
        </div>
      ) : (
        <iframe
          ref={iframeRef}
          className="chat-artifact-frame"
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

// ---------------------------------------------------------------------------
// Collapsible long user message text
// ---------------------------------------------------------------------------

const COLLAPSE_CHARS = 600;
const COLLAPSE_LINES = 8;

function ChatUserText({ text }: { text: string }) {
  const lineCount = useMemo(() => text.split("\n").length, [text]);
  const collapsible =
    text.length > COLLAPSE_CHARS || lineCount > COLLAPSE_LINES;
  const [expanded, setExpanded] = useState(false);

  if (!collapsible) {
    return <div className="msg-text">{text}</div>;
  }

  const collapsed = !expanded;
  return (
    <div className="msg-text-wrap">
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
        aria-expanded={expanded}
        onClick={() => setExpanded((v) => !v)}
      >
        <span className={"fold-chev" + (expanded ? " open" : "")} aria-hidden="true">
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
}

// ---------------------------------------------------------------------------
// ChatWorkspace
// ---------------------------------------------------------------------------

export interface ChatWorkspaceProps {
  chat: ChatThread | null;
  projects: Project[];
  /** P2 #09: chat list used to resolve a fork's parent title (never show t_… ids). */
  chats?: ChatThread[];
  /** Mobile: open the app-level rail drawer (phone has no visible rail). */
  onOpenRail?: () => void;
  messages: MessageView[];
  artifacts: VisualArtifact[];
  harnesses: HarnessInfo[];
  endpoints: InferenceEndpoint[];
  models: string[];
  defaultModel: string;
  onNewChat: () => void;
  /**
   * P2 #08: archive this chat from the standalone chat header. When omitted
   * the header falls back to POSTing /api/v1/threads/{id}/archive directly
   * (the same endpoint the rail uses).
   */
  onArchiveChat?: () => Promise<void>;
  onSend: (
    text: string,
    attachmentIds: string[],
    mode?: "steer" | "queue",
    voiceCall?: boolean,
  ) => Promise<void>;
  onStop: () => Promise<void>;
  onFork: (atMessageId?: string) => Promise<void>;
  onUpdateChatConfig: (patch: {
    title?: string;
    harness_id?: string;
    endpoint_id?: string | null;
    model_override?: string | null;
    effort?: string | null;
  }) => Promise<void>;
  onPromote: (req: PromoteThreadRequest) => Promise<PromoteThreadResponse>;
  onOpenPromoted: (
    resp: PromoteThreadResponse,
    targetMode: "projects" | "design",
  ) => void;
  onUploadAttachment?: (file: File) => Promise<MessageAttachment>;
  /** Wave 2: live voice wiring (shared auto-speak preference + playback). */
  voiceAutoSpeak?: boolean;
  onToggleAutoSpeak?: (next: boolean) => void;
  voiceSummarize?: boolean;
  onToggleVoiceSummarize?: (next: boolean) => void;
  voiceSpeaking?: boolean;
  onStopSpeaking?: () => void;
  voice?: string;
  voices?: VoiceOption[];
  onChangeVoice?: (voiceId: string) => void;
  onError?: (message: string) => void;
}

export function ChatWorkspace({
  chat,
  projects,
  chats,
  onOpenRail,
  messages,
  artifacts,
  harnesses,
  endpoints,
  models,
  defaultModel,
  onNewChat,
  onArchiveChat,
  onSend,
  onStop,
  onFork,
  onUpdateChatConfig,
  onPromote,
  onOpenPromoted,
  onUploadAttachment,
  voiceAutoSpeak = false,
  onToggleAutoSpeak,
  voiceSummarize = true,
  onToggleVoiceSummarize,
  voiceSpeaking = false,
  onStopSpeaking,
  voice,
  voices,
  onChangeVoice,
  onError,
}: ChatWorkspaceProps) {
  // Live send-key preference (Settings: "Send with Enter" vs mod+Enter) so
  // the composer keydown honors whatever the user picked.
  const [sendKey, setSendKey] = useState<"enter" | "mod-enter">("enter");
  // Live ref mirror for the shell's shouldSubmitOnKeyDown contract: the
  // keydown handler reads the current preference without re-subscribing.
  const sendKeyRef = useRef(sendKey);
  useEffect(
    () =>
      subscribePreferences((prefs) => {
        setSendKey(prefs.sendKey);
        sendKeyRef.current = prefs.sendKey;
      }),
    [],
  );

  // Rename state
  const [titleDraft, setTitleDraft] = useState<string | null>(null);
  const [forking, setForking] = useState(false);
  const [archiving, setArchiving] = useState(false);
  const [removeError, setRemoveError] = useState<string | null>(null);
  // P2 #11: quiet composer — the secondary runtime settings popover.
  const [runtimeSettingsOpen, setRuntimeSettingsOpen] = useState(false);

  // Composer state. Stage F: the prompt is a persistent draft keyed by the
  // chat, so switching chats or modes never wipes typed text.
  const draftKey = chat !== null ? `chat:${chat.id}` : "";
  const [text, setText] = useState("");
  const [sending, setSending] = useState(false);
  const [uploading, setUploading] = useState(false);
  const [dragging, setDragging] = useState(false);
  const [pendingAttachments, setPendingAttachments] = useState<
    MessageAttachment[]
  >([]);
  const [errorBanner, setErrorBanner] = useState<string | null>(null);

  // Scroll tracking
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const inputRef = useRef<HTMLTextAreaElement | null>(null);
  const fileRef = useRef<HTMLInputElement | null>(null);
  const stickBottomRef = useRef(true);
  const [showJumpLatest, setShowJumpLatest] = useState(false);

  // Promote modal & completed handoff cache (keyed by chat.id)
  const [promoteOpen, setPromoteOpen] = useState(false);
  const [promoteMode, setPromoteMode] = useState<"existing" | "new">("existing");
  const [promoteProjectId, setPromoteProjectId] = useState("");
  const [promotePath, setPromotePath] = useState("");
  const [promoteName, setPromoteName] = useState("");
  const [promoteTitle, setPromoteTitle] = useState("");
  const [promoteBranch, setPromoteBranch] = useState("");
  const [promoteBrief, setPromoteBrief] = useState("");
  const [promoteStartTurn, setPromoteStartTurn] = useState(false);
  const [promoting, setPromoting] = useState(false);
  const [promoteError, setPromoteError] = useState<string | null>(null);
  const [handoffBusyKey, setHandoffBusyKey] = useState<string | null>(null);
  const [promotedByChat, setPromotedByChat] = useState<
    Record<string, PromoteThreadResponse>
  >({});

  const activeProjects = useMemo(
    () => projects.filter((p) => !p.archived_at),
    [projects],
  );

  // Reset per-chat ephemeral input state when switching chats
  useEffect(() => {
    setTitleDraft(null);
    setPendingAttachments([]);
    setErrorBanner(null);
    setRemoveError(null);
    setRuntimeSettingsOpen(false);
    setPromoteOpen(false);
    setPromoteError(null);
    stickBottomRef.current = true;
    setShowJumpLatest(false);
    // Hydrate this chat's draft ("" when none was stored).
    setText(chat !== null ? loadDraft(`chat:${chat.id}`) : "");
  }, [chat?.id]);

  const liveStatus = useThreadLiveStatus(chat?.id ?? null);
  const transcript = useThreadTranscript(chat?.id ?? null);
  const live = useMemo(
    () => ({ ...liveStatus, transcript }),
    [liveStatus, transcript],
  );

  // Auto-grow textarea height smoothly
  useLayoutEffect(() => {
    const el = inputRef.current;
    if (!el) return;
    el.style.height = "auto";
    const next = Math.min(220, Math.max(54, el.scrollHeight));
    el.style.height = `${next}px`;
  }, [text, chat?.id]);

  const isRunning =
    live.session?.status === "running" || live.session?.status === "stopping";
  const now = useNow(isRunning);
  const startedMs = live.session?.started_at
    ? Date.parse(live.session.started_at)
    : NaN;
  const elapsedMs = Number.isFinite(startedMs)
    ? Math.max(0, now - startedMs)
    : NaN;

  const hasLiveTranscript =
    live.hasRun ||
    isRunning ||
    live.transcript.text !== "" ||
    live.transcript.thought !== "" ||
    live.transcript.tools.length > 0 ||
    live.transcript.plan.length > 0 ||
    live.transcript.done !== null ||
    live.transcript.stopped !== null;

  // Keep transcript pinned to bottom if user hasn't scrolled up
  useEffect(() => {
    const el = scrollRef.current;
    if (!el || !stickBottomRef.current) return;
    el.scrollTop = el.scrollHeight;
  }, [
    chat?.id,
    messages.length,
    live.transcript.text,
    live.transcript.tools.length,
    live.transcript.thought,
    hasLiveTranscript,
  ]);

  // Artifacts grouped by turn_id so inline visuals render under their turn
  const { artifactsByTurn, orphanArtifacts } = useMemo(() => {
    const turnIds = new Set(messages.map((m) => m.turn_id));
    const abt = new Map<string, VisualArtifact[]>();
    const orphans: VisualArtifact[] = [];
    for (const a of artifacts) {
      if (a.turn_id && turnIds.has(a.turn_id)) {
        const list = abt.get(a.turn_id) ?? [];
        list.push(a);
        abt.set(a.turn_id, list);
      } else {
        orphans.push(a);
      }
    }
    return { artifactsByTurn: abt, orphanArtifacts: orphans };
  }, [artifacts, messages]);

  const promoteCards = useMemo(() => {
    if (!chat) return [];
    return collectPromoteCards(
      chat,
      live.transcript.tools,
      messages,
      projects,
      promotedByChat[chat.id] ?? null,
    );
  }, [chat, live.transcript.tools, messages, projects, promotedByChat]);

  const currentHarness =
    chat?.harness_id && chat.harness_id !== "" ? chat.harness_id : "native";
  const harnessChoices = useMemo(() => {
    const list = harnesses.filter(
      (h) => h.status === "ready" || h.id === currentHarness,
    );
    if (!list.some((h) => h.id === currentHarness)) {
      return [
        {
          id: currentHarness,
          name: harnessName(currentHarness, harnesses),
          driver: currentHarness === "native" ? "native" : "acp",
          status: "ready",
        } satisfies HarnessInfo,
        ...list,
      ];
    }
    return list;
  }, [harnesses, currentHarness]);

  // External provider-backed harnesses (antigravity, claude-code, codex…)
  // talk to their own API and offer only their own models via
  // GET /api/v1/harnesses/{id}/models; endpoint-backed harnesses (native and
  // opencode) route through Workbench's endpoints (and opencode additionally
  // surfaces its own Go/Zen catalog). Mirrors TomteWorkspace + backend
  // (*Server).harnessUsesEndpoint.
  const usesEndpoint = harnessUsesEndpoint(currentHarness, harnesses);
  const isPluginHarness = currentHarness !== "native";
  const [harnessModels, setHarnessModels] = useState<{
    id: string;
    models: HarnessModel[];
  } | null>(() => {
    const cached = getCachedHarnessModels(currentHarness);
    return cached !== null ? { id: currentHarness, models: cached } : null;
  });
  const [loadingHarnessModels, setLoadingHarnessModels] = useState(false);
  useEffect(() => {
    if (!isPluginHarness) {
      setHarnessModels(null);
      setLoadingHarnessModels(false);
      return;
    }
    const cached = getCachedHarnessModels(currentHarness);
    if (cached !== null) {
      setHarnessModels({ id: currentHarness, models: cached });
      setLoadingHarnessModels(false);
      return;
    }
    let cancel = false;
    setLoadingHarnessModels(true);
    fetchHarnessModels(currentHarness)
      .then((list) => {
        if (cancel) return;
        setHarnessModels({ id: currentHarness, models: list });
        setLoadingHarnessModels(false);
      })
      .catch(() => {
        if (cancel) return;
        // Do not cache transient errors so the next switch retries cleanly.
        setHarnessModels({ id: currentHarness, models: [] });
        setLoadingHarnessModels(false);
      });
    return () => {
      cancel = true;
    };
  }, [currentHarness, isPluginHarness]);
  const harnessModelList =
    harnessModels && harnessModels.id === currentHarness
      ? harnessModels.models
      : null;

  const currentEndpointId = chat?.endpoint_id ?? "";
  const activeEndpoints = useMemo(
    () =>
      endpoints.filter(
        (ep) => !ep.archived_at || ep.id === currentEndpointId,
      ),
    [endpoints, currentEndpointId],
  );

  const selectedEndpoint = activeEndpoints.find(
    (ep) => ep.id === currentEndpointId,
  );
  const currentModel = chat?.model_override ?? "";

  // The effective default: for external provider-backed harnesses, the first
  // model in the harness catalog (or "" so the picker displays "<Harness>
  // default"); for endpoint-backed harnesses (native, opencode), the env
  // default model, else the first model the selected endpoint (or the first
  // live endpoint) probes. A fresh install (endpoints in SQLite, no
  // HIRDFORGE_WORKBENCH_MODEL) must not show a dead "default" label — the
  // header names the model the first message will actually run on.
  // An external CLI harness (codex-cli, gemini-cli, …) runs on whatever its
  // own CLI is configured with. The native server's default model must never
  // be claimed as this thread's model — that misreads as "my Codex CLI
  // thread runs on swarm1". So an endpoint-less harness with no catalog probe
  // result shows "<Harness> default" instead of any probed/env model.
  const effectiveDefaultModel = useMemo(() => {
    if (!usesEndpoint) {
      const fromHarness = (harnessModelList ?? [])
        .map((m) => m.value.trim())
        .find((v) => v !== "");
      return fromHarness ?? "";
    }
    const envDefault = defaultModel.trim();
    if (envDefault !== "") return envDefault;
    const source =
      selectedEndpoint ??
      activeEndpoints.find((ep) => ep.models && ep.models.length > 0);
    if (!source) return "";
    return (source.models ?? []).find((m) => m.trim() !== "")?.trim() ?? "";
  }, [
    usesEndpoint,
    harnessModelList,
    defaultModel,
    selectedEndpoint,
    activeEndpoints,
  ]);

  const modelChoices = useMemo(() => {
    const seen = new Set<string>();
    const out: string[] = [];
    const add = (m: string) => {
      const trimmed = m.trim();
      if (trimmed !== "" && !seen.has(trimmed)) {
        seen.add(trimmed);
        out.push(trimmed);
      }
    };
    if (!usesEndpoint) {
      // An external provider-backed harness offers its own models only —
      // local endpoint models do not apply (and would be rejected by the
      // harness).
      for (const m of harnessModelList ?? []) add(m.value);
    } else {
      if (selectedEndpoint) {
        for (const m of selectedEndpoint.models) add(m);
      } else {
        for (const ep of activeEndpoints) {
          for (const m of ep.models) add(m);
        }
      }
      for (const m of models) add(m);
      // OpenCode routes through Workbench endpoints AND can also run its own
      // Go/Zen catalog models.
      if (isPluginHarness) {
        for (const m of harnessModelList ?? []) add(m.value);
      }
    }
    if (currentModel !== "") add(currentModel);
    return out;
  }, [
    usesEndpoint,
    isPluginHarness,
    harnessModelList,
    selectedEndpoint,
    activeEndpoints,
    models,
    currentModel,
  ]);

  const currentEffort = chat?.effort ?? "";
  const effortChoices = useMemo(() => {
    const base = [
      { value: "", label: "off" },
      { value: "low", label: "low" },
      { value: "medium", label: "medium" },
      { value: "high", label: "high" },
    ];
    if (
      currentEffort !== "" &&
      !base.some((e) => e.value === currentEffort)
    ) {
      return [...base, { value: currentEffort, label: currentEffort }];
    }
    return base;
  }, [currentEffort]);

  // P2 #09: resolve the parent's human title from the loaded chat list so the
  // header never prints a raw "t_…" internal thread id.
  const lineageTitleMap = useMemo(() => {
    const m = new Map<string, string>();
    for (const c of chats ?? []) {
      if (c.title) m.set(c.id, c.title);
    }
    return m;
  }, [chats]);

  // Empty landing state when no chat is selected
  if (chat === null) {
    return (
      <div className="chat-workspace" data-chat-workspace>
        <div className="chat-empty" data-chat-empty>
          <div className="empty-mark" aria-hidden="true">
            ◆
          </div>
          <h1 className="empty-title">Standalone Chat</h1>
          <p className="empty-sub">
            Start a standalone conversation — any connected harness or model,
            zero repo required
          </p>
          <div className="empty-actions">
            <button
              type="button"
              className="btn btn-primary"
              data-chat-empty-new
              onClick={onNewChat}
            >
              <PlusIcon />
              <span>New chat</span>
            </button>
          </div>
        </div>
      </div>
    );
  }

  const handleScroll = (): void => {
    const el = scrollRef.current;
    if (!el) return;
    const distFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    const atBottom = distFromBottom <= 48;
    stickBottomRef.current = atBottom;
    setShowJumpLatest(!atBottom);
  };

  const scrollToLatest = (): void => {
    const el = scrollRef.current;
    if (!el) return;
    stickBottomRef.current = true;
    el.scrollTop = el.scrollHeight;
    setShowJumpLatest(false);
  };

  const harnessLocked = messages.length > 0 || isRunning;
  // Wave 3.6 dogfood fix: with no explicit model_override (and nothing the
  // backend reported), an external CLI harness must display "<Harness>
  // default" — never the native server's default model, which would imply
  // the CLI thread runs on a local model (e.g. "swarm1").
  const displayModel =
    currentModel ||
    chat.session?.model ||
    effectiveDefaultModel ||
    (isPluginHarness
      ? harnessDefaultModelLabel(currentHarness, harnesses)
      : "default");
  const lineageId = chat.source_thread_id || chat.forked_from_thread_id || null;
  const lineageText = lineageLabel(lineageId, lineageTitleMap);

  // P2 #08: archive this chat from the header. Falls back to the same
  // /api/v1/threads/{id}/archive endpoint the rail uses.
  const handleArchive = async (): Promise<void> => {
    if (archiving) return;
    setArchiving(true);
    setRemoveError(null);
    try {
      if (onArchiveChat) {
        await onArchiveChat();
      } else {
        await api.archiveThread(chat.id);
      }
    } catch (e) {
      setRemoveError(e instanceof Error ? e.message : String(e));
    } finally {
      setArchiving(false);
    }
  };

  // Handlers
  const commitRename = async (): Promise<void> => {
    if (titleDraft === null) return;
    const next = titleDraft.trim();
    setTitleDraft(null);
    if (next === "" || next === chat.title) return;
    try {
      await onUpdateChatConfig({ title: next });
      setErrorBanner(null);
    } catch (e) {
      setErrorBanner(e instanceof Error ? e.message : String(e));
    }
  };

  const handleConfigPatch = async (patch: {
    title?: string;
    harness_id?: string;
    endpoint_id?: string | null;
    model_override?: string | null;
    effort?: string | null;
  }): Promise<void> => {
    // Switching harnesses before the first message resets a model pinned to
    // the previous harness's catalog (both native -> antigravity and
    // antigravity -> native), and drops endpoint_id when moving onto a
    // provider-backed harness that routes no endpoint.
    if (patch.harness_id !== undefined && patch.harness_id !== currentHarness) {
      if (patch.model_override === undefined) patch.model_override = null;
      if (
        !harnessUsesEndpoint(patch.harness_id, harnesses) &&
        patch.endpoint_id === undefined
      ) {
        patch.endpoint_id = null;
      }
    }
    try {
      await onUpdateChatConfig(patch);
      setErrorBanner(null);
    } catch (e) {
      setErrorBanner(e instanceof Error ? e.message : String(e));
    }
  };

  const handleFork = async (atMessageId?: string): Promise<void> => {
    if (forking) return;
    setForking(true);
    try {
      await onFork(atMessageId);
      setErrorBanner(null);
    } catch (e) {
      setErrorBanner(e instanceof Error ? e.message : String(e));
    } finally {
      setForking(false);
    }
  };

  const handleExportMarkdown = (): void => {
    const md = buildConversationMarkdown(chat, messages, displayModel);
    const blob = new Blob([md], { type: "text/markdown;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const anchor = document.createElement("a");
    const safeName =
      (chat.title || "")
        .toLowerCase()
        .replace(/[^a-z0-9._-]+/g, "-")
        .replace(/^-+|-+$/g, "") || `chat-${chat.id}`;
    anchor.href = url;
    anchor.download = `${safeName}.md`;
    document.body.appendChild(anchor);
    anchor.click();
    anchor.remove();
    window.setTimeout(() => URL.revokeObjectURL(url), 1000);
  };

  const handleUploadFiles = async (
    files: FileList | File[] | null,
  ): Promise<void> => {
    if (!onUploadAttachment || !files || files.length === 0 || isRunning) {
      return;
    }
    setUploading(true);
    setErrorBanner(null);
    try {
      for (const file of Array.from(files)) {
        const uploaded = await onUploadAttachment(file);
        setPendingAttachments((prev) => [...prev, uploaded]);
      }
    } catch (e) {
      setErrorBanner(e instanceof Error ? e.message : String(e));
    } finally {
      setUploading(false);
      if (fileRef.current) fileRef.current.value = "";
    }
  };

  const handleSend = async (mode?: "steer" | "queue"): Promise<void> => {
    if (sending || uploading) return;
    const trimmed = text.trim();
    const attachmentIds = isRunning ? [] : pendingAttachments.map((a) => a.id);
    if (trimmed === "" && attachmentIds.length === 0) return;

    const draftText = text;
    const draftAttachments = pendingAttachments;

    setSending(true);
    setErrorBanner(null);
    setText("");
    if (draftKey !== "") clearDraft(draftKey);
    if (!isRunning) setPendingAttachments([]);

    try {
      // Stage F: a running send queues unless an explicit steer intent
      // (the Steer button / Alt+Enter) says otherwise.
      await onSend(
        trimmed,
        attachmentIds,
        isRunning ? (mode === "steer" ? "steer" : "queue") : mode,
      );
      stickBottomRef.current = true;
    } catch (e) {
      setText((cur) => (cur === "" ? draftText : cur));
      if (!isRunning) {
        setPendingAttachments((cur) =>
          cur.length === 0 ? draftAttachments : cur,
        );
      }
      setErrorBanner(e instanceof Error ? e.message : String(e));
    } finally {
      setSending(false);
    }
  };

  const openPromoteModal = (prefill?: {
    title?: string;
    branch?: string;
    brief?: string;
    projectId?: string;
    projectPath?: string;
    projectName?: string;
  }): void => {
    const useNew =
      Boolean(prefill?.projectPath && !prefill?.projectId) ||
      activeProjects.length === 0;
    setPromoteMode(useNew ? "new" : "existing");
    setPromoteProjectId(
      prefill?.projectId || activeProjects[0]?.id || "",
    );
    setPromotePath(prefill?.projectPath || "");
    setPromoteName(prefill?.projectName || "");
    setPromoteTitle(prefill?.title || chat.title || "Promoted from chat");
    setPromoteBranch(prefill?.branch || "");
    setPromoteBrief(prefill?.brief || promoteSeedBrief(buildBriefSeed(messages)));
    setPromoteError(null);
    setPromoteOpen(true);
  };

  const submitPromote = async (
    targetMode: "projects" | "design",
  ): Promise<void> => {
    if (promoting) return;
    setPromoteError(null);

    if (promoteMode === "existing" && !promoteProjectId) {
      setPromoteError("Select an existing project to promote into.");
      return;
    }
    if (promoteMode === "new" && promotePath.trim() === "") {
      setPromoteError("Enter a local directory path for the new project.");
      return;
    }

    const req: PromoteThreadRequest =
      promoteMode === "existing"
        ? {
            project_id: promoteProjectId,
            ...(promoteTitle.trim() ? { title: promoteTitle.trim() } : {}),
            ...(promoteBranch.trim() ? { branch: promoteBranch.trim() } : {}),
            ...(promoteBrief.trim() ? { brief: promoteBrief.trim() } : {}),
            start_turn: promoteStartTurn,
          }
        : {
            create_project: true,
            project_path: promotePath.trim(),
            ...(promoteName.trim() ? { project_name: promoteName.trim() } : {}),
            ...(promoteTitle.trim() ? { title: promoteTitle.trim() } : {}),
            ...(promoteBranch.trim() ? { branch: promoteBranch.trim() } : {}),
            ...(promoteBrief.trim() ? { brief: promoteBrief.trim() } : {}),
            start_turn: promoteStartTurn,
          };

    setPromoting(true);
    try {
      const resp = await onPromote(req);
      setPromotedByChat((prev) => ({ ...prev, [chat.id]: resp }));
      setPromoteOpen(false);
      onOpenPromoted(resp, targetMode);
    } catch (e) {
      setPromoteError(e instanceof Error ? e.message : String(e));
    } finally {
      setPromoting(false);
    }
  };

  const handleHandoffOpen = async (
    card: PromoteCardItem,
    targetMode: "projects" | "design",
  ): Promise<void> => {
    if (card.response) {
      onOpenPromoted(card.response, targetMode);
      return;
    }
    if (!card.targetProjectId && !card.projectPath) {
      openPromoteModal({
        title: card.targetTitle,
        branch: card.branch,
        brief: card.brief,
      });
      return;
    }
    setHandoffBusyKey(card.key);
    setErrorBanner(null);
    try {
      const req: PromoteThreadRequest = card.targetProjectId
        ? {
            project_id: card.targetProjectId,
            title: card.targetTitle,
            ...(card.branch ? { branch: card.branch } : {}),
            ...(card.brief ? { brief: card.brief } : {}),
          }
        : {
            create_project: true,
            project_path: card.projectPath,
            ...(card.targetProjectName ? { project_name: card.targetProjectName } : {}),
            title: card.targetTitle,
            ...(card.branch ? { branch: card.branch } : {}),
            ...(card.brief ? { brief: card.brief } : {}),
          };
      const resp = await onPromote(req);
      setPromotedByChat((prev) => ({ ...prev, [chat.id]: resp }));
      onOpenPromoted(resp, targetMode);
    } catch (e) {
      setErrorBanner(e instanceof Error ? e.message : String(e));
    } finally {
      setHandoffBusyKey(null);
    }
  };

  const canAttach = Boolean(onUploadAttachment) && !isRunning && !uploading;
  const canSend =
    !sending &&
    !uploading &&
    (isRunning
      ? text.trim() !== ""
      : text.trim() !== "" || pendingAttachments.length > 0);

  const lastTool = live.transcript.tools[live.transcript.tools.length - 1];
  const liveActivity =
    lastTool !== undefined &&
    lastTool.end === undefined &&
    lastTool.denied === undefined
      ? `running ${lastTool.tool}`
      : live.transcript.text === ""
        ? "thinking"
        : "writing";

  return (
    <div className="chat-workspace" data-chat-workspace data-chat-id={chat.id}>
      {/* Header bar */}
      <header className="chat-head">
        {onOpenRail ? (
          <button
            type="button"
            className="icon-btn mobile-only"
            aria-label="open chats menu"
            data-chat-mobile-menu
            onClick={onOpenRail}
          >
            <MenuIcon />
          </button>
        ) : null}
        <div className="chat-head-main">
          <div className="chat-title-row">
            {titleDraft !== null ? (
              <input
                className="title-input"
                data-chat-title-input
                aria-label="Chat title"
                autoFocus
                maxLength={120}
                value={titleDraft}
                onFocus={(ev) => ev.currentTarget.select()}
                onChange={(ev) => setTitleDraft(ev.target.value)}
                onBlur={() => void commitRename()}
                onKeyDown={(ev) => {
                  if (ev.key === "Enter") {
                    ev.preventDefault();
                    void commitRename();
                  } else if (ev.key === "Escape") {
                    ev.preventDefault();
                    setTitleDraft(null);
                  }
                }}
              />
            ) : (
              <>
                <h1
                  className="view-title renamable"
                  data-chat-title
                  title={`${chat.title || "Untitled chat"} — double-click to rename`}
                  onDoubleClick={() => setTitleDraft(chat.title || "")}
                >
                  {chat.title || "Untitled chat"}
                </h1>
                <button
                  type="button"
                  className="icon-btn chat-rename-btn"
                  data-chat-rename
                  aria-label="Rename chat"
                  title="Rename chat"
                  onClick={() => setTitleDraft(chat.title || "")}
                >
                  <PencilIcon />
                </button>
              </>
            )}
          </div>

          <div className="chat-head-chips">
            <span className="chip mono chat-head-chip" title="Active harness">
              {harnessName(currentHarness, harnesses)}
            </span>
            <span className="chip mono chat-head-chip" title="Active model">
              {displayModel}
            </span>
            {lineageId && (
              <span
                className="chip chat-lineage-chip"
                data-chat-lineage
                title={lineageText}
              >
                <BranchIcon />
                {lineageText}
              </span>
            )}
            {isRunning && (
              <span
                className={"pill " + (live.held ? "pill-stopping" : "pill-live")}
              >
                <span
                  className={"dot " + (live.held ? "dot-wait" : "dot-live")}
                  aria-hidden="true"
                />
                {live.held
                  ? "held"
                  : live.session?.status === "stopping"
                    ? "stopping"
                    : "live"}
              </span>
            )}
          </div>
        </div>

        <div className="chat-head-actions">
          <button
            type="button"
            className="btn btn-quiet"
            data-chat-fork
            disabled={forking}
            onClick={() => void handleFork()}
            title="Fork this conversation into a new chat"
          >
            <BranchIcon />
            <span>{forking ? "Forking…" : "Fork"}</span>
          </button>
          <button
            type="button"
            className="btn btn-quiet"
            data-chat-archive
            disabled={archiving}
            onClick={() => void handleArchive()}
            title="Archive this chat"
          >
            <ArchiveIcon />
            <span>{archiving ? "Archiving…" : "Archive"}</span>
          </button>
          <button
            type="button"
            className="btn btn-quiet"
            data-chat-export
            onClick={handleExportMarkdown}
            title="Download conversation as Markdown"
          >
            <DownloadIcon />
            <span>Export .md</span>
          </button>
          <button
            type="button"
            className="btn btn-quiet chat-promote-btn"
            data-chat-promote-open
            onClick={() => openPromoteModal()}
          >
            Promote to Project →
          </button>
        </div>
      </header>

      {/* Scrollable transcript */}
      <div
        ref={scrollRef}
        className="chat-scroll"
        onScroll={handleScroll}
      >
        <div className="chat-column">
          {messages.length === 0 && !hasLiveTranscript && (
            <div className="chat-intro" data-chat-intro>
              <div className="intro-mark" aria-hidden="true">
                ◆
              </div>
              <div className="intro-title">
                {chat.title || "New standalone chat"}
              </div>
              <div className="empty-sub">
                Running with{" "}
                <span className="mono">
                  {harnessName(currentHarness, harnesses)}
                </span>{" "}
                · <span className="mono">{displayModel}</span>. Switch models
                mid-thread or promote this conversation into a project anytime.
              </div>
            </div>
          )}

          {messages.length > 0 && (
            <div className="chat-messages" data-chat-messages>
              {(() => {
                const lastAssistantIndex = (() => {
                  for (let i = messages.length - 1; i >= 0; i -= 1) {
                    if (messages[i].role === "assistant") return i;
                  }
                  return -1;
                })();
                return messages.map((m, mIdx) => {
                const msgArtifacts =
                  m.role === "assistant"
                    ? (artifactsByTurn.get(m.turn_id) ?? [])
                    : [];

                if (m.role === "user") {
                  // Automated wakes (round prompts, subagent/PR wakes) render
                  // as a quiet 1-line WakeFold — never as a user box.
                  if (detectWake(m.text, m.origin) !== null) {
                    return (
                      <div
                        key={m.id}
                        className="chat-msg"
                        data-msg={m.id}
                        data-msg-role="wake"
                      >
                        <WakeFold text={m.text} origin={m.origin} />
                      </div>
                    );
                  }
                  return (
                    <div
                      key={m.id}
                      className="chat-msg chat-msg-user-wrap"
                      data-msg={m.id}
                      data-msg-role="user"
                    >
                      <div className="msg-user">
                        {m.text !== "" && <ChatUserText text={m.text} />}
                        {(m.attachments ?? []).length > 0 && (
                          <div className="attachments">
                            {(m.attachments ?? []).map((a) => (
                              <span
                                className="chip mono attachment-chip"
                                key={a.id}
                                title={a.path}
                              >
                                <PaperclipIcon />
                                {a.name}
                              </span>
                            ))}
                          </div>
                        )}
                      </div>
                      <div className="chat-msg-user-actions">
                        <button
                          type="button"
                          className="chat-msg-act"
                          data-chat-fork-msg={m.id}
                          title="Fork conversation from this message"
                          onClick={() => void handleFork(m.id)}
                        >
                          <BranchIcon />
                          <span>Fork</span>
                        </button>
                      </div>
                    </div>
                  );
                }

                return (
                  <div
                    key={m.id}
                    className="chat-msg"
                    data-msg={m.id}
                    data-msg-role="assistant"
                  >
                    <AssistantReplyText
                      text={m.text}
                      isLatestTurn={mIdx === lastAssistantIndex}
                      className="msg-assistant md"
                    />
                    {msgArtifacts.length > 0 && (
                      <div className="chat-artifact-list">
                        {msgArtifacts.map((art) => (
                          <ChatArtifactCard key={art.id} artifact={art} />
                        ))}
                      </div>
                    )}
                    <div className="chat-msg-meta">
                      {m.created_at && (
                        <span>{formatMessageTime(m.created_at)}</span>
                      )}
                      {shortModelLabel(displayModel) !== "" && (
                        <span className="mono" title={displayModel}>
                          · {shortModelLabel(displayModel)}
                        </span>
                      )}
                      <div className="chat-msg-hover-acts">
                        {m.text !== "" && (
                          <CopyButton text={m.text} label="Copy message" />
                        )}
                        <button
                          type="button"
                          className="chat-msg-act"
                          data-chat-fork-msg={m.id}
                          title="Fork conversation from this message"
                          onClick={() => void handleFork(m.id)}
                        >
                          <BranchIcon />
                          <span>Fork</span>
                        </button>
                      </div>
                    </div>
                  </div>
                 );
                });
              })()}
            </div>
          )}

          {orphanArtifacts.length > 0 && (
            <div className="chat-artifact-list">
              {orphanArtifacts.map((art) => (
                <ChatArtifactCard key={art.id} artifact={art} />
              ))}
            </div>
          )}

          {/* Live streaming transcript */}
          {hasLiveTranscript && (
            <div className="stream-card" data-chat-live>
              {live.reconnected && (
                <div className="view-sub">
                  <span className="chip" data-reconnected>
                    stream reconnected — transcript re-hydrated, gap flagged
                  </span>
                </div>
              )}

              <PlanList entries={live.transcript.plan} />

              <ThoughtFold text={live.transcript.thought} />

              <ToolFold
                key={`chat-tools:${live.session?.id ?? chat.id}`}
                tools={live.transcript.tools}
                pinLatest
              />

              {live.transcript.text !== "" && (
                <div
                  className={
                    "stream-text md" + (isRunning ? " is-streaming" : "")
                  }
                  data-stream-text
                >
                  <Markdown text={live.transcript.text} />
                </div>
              )}

              {isRunning && (
                <div
                  className={"working" + (live.held ? " waiting" : "")}
                  data-working
                  aria-live="polite"
                >
                  <span
                    className={"dot " + (live.held ? "dot-wait" : "dot-live")}
                    aria-hidden="true"
                  />
                  <span className="working-text">
                    {live.held ? "waiting for your decision" : liveActivity}
                  </span>
                  {Number.isFinite(elapsedMs) && (
                    <span className="meta-item mono">
                      {formatElapsed(elapsedMs)}
                    </span>
                  )}
                </div>
              )}

              {live.transcript.done !== null && (
                <div className="view-sub" data-done-row>
                  {live.transcript.done.ok ? (
                    <span className="pill pill-live" data-done-badge>
                      <span className="dot dot-ok" aria-hidden="true" />
                      done
                    </span>
                  ) : (
                    <span className="pill pill-stopping" data-done-badge>
                      <span className="dot dot-err" aria-hidden="true" />
                      failed
                    </span>
                  )}
                  {live.transcript.done.evidence.tool_calls > 0 && (
                    <span className="chip chip-ev" data-evidence-chip>
                      {live.transcript.done.evidence.tool_calls} tools
                    </span>
                  )}
                  <span className="chip chip-ev" data-evidence-chip>
                    {live.transcript.done.evidence.duration_ms}ms
                  </span>
                  {live.transcript.done.error !== undefined && (
                    <span className="meta">{live.transcript.done.error}</span>
                  )}
                </div>
              )}
            </div>
          )}

          {/* Inline promote_to_project Proposal / Handoff Cards */}
          {promoteCards.map((card) => {
            const busy = handoffBusyKey === card.key;
            return (
              <div
                key={card.key}
                className="chat-handoff-card"
                data-promote-handoff-card
              >
                <div className="chat-handoff-head">
                  <span className="chat-handoff-badge">
                    <span
                      className={
                        "dot " + (card.pending ? "dot-live" : "dot-ok")
                      }
                      aria-hidden="true"
                    />
                    {card.targetThreadId
                      ? "Promoted to Project"
                      : card.pending
                        ? "Promoting to Project…"
                        : "Project Handoff Proposal"}
                  </span>
                  <div className="chat-handoff-meta">
                    <span className="chat-handoff-project">
                      {card.targetProjectName}
                    </span>
                    {card.branch !== "" && (
                      <span className="chip mono">{card.branch}</span>
                    )}
                  </div>
                </div>

                <div className="chat-handoff-title">{card.targetTitle}</div>

                {card.brief.trim() !== "" && (
                  <p className="chat-handoff-brief">
                    {excerptText(card.brief, 240)}
                  </p>
                )}

                <div className="chat-handoff-actions">
                  <button
                    type="button"
                    className="btn btn-primary"
                    data-promote-open-projects
                    disabled={busy}
                    onClick={() => void handleHandoffOpen(card, "projects")}
                  >
                    Open in Projects →
                  </button>
                  <button
                    type="button"
                    className="btn"
                    data-promote-open-design
                    disabled={busy}
                    onClick={() => void handleHandoffOpen(card, "design")}
                  >
                    Open in Design →
                  </button>
                </div>
              </div>
            );
          })}
        </div>
      </div>

      {/* Bottom composer dock */}
      <div className="chat-dock">
        {showJumpLatest && (
          <button
            type="button"
            className="jump-latest"
            onClick={scrollToLatest}
          >
            <ArrowDownIcon />
            <span>Jump to latest</span>
          </button>
        )}

        {errorBanner && (
          <div className="banner" role="alert">
            <span className="banner-text">{errorBanner}</span>
            <button
              type="button"
              className="banner-x"
              aria-label="Dismiss error"
              onClick={() => setErrorBanner(null)}
            >
              <CloseIcon />
            </button>
          </div>
        )}

        {removeError && (
        <div className="banner" role="alert" data-chat-archive-error>
          <span className="banner-text">{removeError}</span>
          <button
            type="button"
            className="banner-x"
            aria-label="Dismiss error"
            onClick={() => setRemoveError(null)}
          >
            <CloseIcon />
          </button>
        </div>
      )}

      <ComposerShell
          formClassName={"chat-composer" + (dragging ? " dragging" : "")}
          formProps={{
            // data-* rides through formProps; the cast keeps attribute-name
            // typing strict while letting the shell spread it onto the form.
            ...({ "data-chat-composer": "" } as React.ComponentProps<"form">),
            onDragOver: (ev) => {
              if (
                !canAttach ||
                !Array.from(ev.dataTransfer.types).includes("Files")
              ) {
                return;
              }
              ev.preventDefault();
              setDragging(true);
            },
            onDragLeave: (ev) => {
              if (ev.currentTarget.contains(ev.relatedTarget as Node | null)) {
                return;
              }
              setDragging(false);
            },
            onDrop: (ev) => {
              if (!canAttach || ev.dataTransfer.files.length === 0) return;
              ev.preventDefault();
              setDragging(false);
              void handleUploadFiles(ev.dataTransfer.files);
            },
            // The single send trigger for the idle path: the Send button is
            // type="submit" and the Enter keydown lets the form submit. The
            // shell preventDefaults before this runs, and handleSend guards
            // against re-entry, so there is exactly one send per intent.
            onSubmit: (ev) => {
              ev.preventDefault();
              if (!isRunning) void handleSend();
            },
          }}
           selectors={
             // P2 #11: quiet composer — one primary Model selector, with
             // Harness/Endpoint/Effort tucked into a Settings popover
             // (matching the quiet Projects composer pattern).
             <div className="chat-selectors" data-chat-selectors>
               <label className="chat-selector chat-selector-primary">
                 <span className="chat-selector-label">Model</span>
                 <select
                   className="chat-select mono"
                   data-chat-model-select
                   aria-label="Model"
                   value={currentModel}
                   onChange={(ev) =>
                     void handleConfigPatch({
                       model_override: ev.target.value || null,
                     })
                   }
                 >
                   <option value="">
                     {effectiveDefaultModel
                       ? `Default (${effectiveDefaultModel})`
                       : loadingHarnessModels
                         ? `Loading ${harnessName(currentHarness, harnesses)} models…`
                         : !usesEndpoint
                           ? `${harnessName(currentHarness, harnesses)} default`
                           : "Default"}
                   </option>
                   {modelChoices.map((m) => (
                     <option key={m} value={m}>
                       {m}
                     </option>
                   ))}
                 </select>
               </label>

               <div className="chat-settings-pop" data-chat-settings-pop>
                 <button
                   type="button"
                   className="btn btn-quiet chat-settings-toggle"
                   data-chat-settings-toggle
                   aria-haspopup="true"
                   aria-expanded={runtimeSettingsOpen}
                   title="Runtime settings"
                   onClick={() => setRuntimeSettingsOpen((v) => !v)}
                 >
                   <GearIcon />
                   <span>Settings</span>
                 </button>
                 <div
                   className="chat-settings-panel"
                   data-chat-settings-panel
                   hidden={!runtimeSettingsOpen}
                 >
                   <label className="chat-selector">
                     <span className="chat-selector-label">Harness</span>
                     <select
                       className="chat-select"
                       data-chat-harness-select
                       aria-label="Harness"
                       disabled={harnessLocked}
                       title={
                         harnessLocked
                           ? "Harness cannot be changed after the first message"
                           : "Select harness"
                       }
                       value={currentHarness}
                       onChange={(ev) =>
                         void handleConfigPatch({ harness_id: ev.target.value })
                       }
                     >
                       {harnessChoices.map((h) => (
                         <option key={h.id} value={h.id}>
                           {h.name}
                         </option>
                       ))}
                     </select>
                   </label>

                   {usesEndpoint && activeEndpoints.length > 0 && (
                     <label className="chat-selector">
                       <span className="chat-selector-label">Endpoint</span>
                       <select
                         className="chat-select"
                         data-chat-endpoint-select
                         aria-label="Endpoint"
                         value={currentEndpointId}
                         onChange={(ev) => {
                           const nextEndpointId = ev.target.value || null;
                           void handleConfigPatch({ endpoint_id: nextEndpointId });
                         }}
                       >
                         <option value="">Default</option>
                         {activeEndpoints.map((ep) => (
                           <option key={ep.id} value={ep.id}>
                             {ep.name}
                           </option>
                         ))}
                       </select>
                     </label>
                   )}

                   <label className="chat-selector">
                     <span className="chat-selector-label">Effort</span>
                     <select
                       className="chat-select"
                       data-chat-effort-select
                       aria-label="Reasoning effort"
                       value={currentEffort}
                       onChange={(ev) =>
                         void handleConfigPatch({
                           effort: ev.target.value || null,
                         })
                       }
                     >
                       {effortChoices.map((e) => (
                         <option key={e.value || "__off"} value={e.value}>
                           {e.label}
                         </option>
                       ))}
                     </select>
                   </label>
                 </div>
               </div>
             </div>
           }
          topBanner={
            pendingAttachments.length > 0 ? (
              <div className="chat-composer-attachments">
                {pendingAttachments.map((a) => (
                  <span className="chip mono attachment-chip" key={a.id}>
                    <PaperclipIcon />
                    {a.name}
                    <button
                      type="button"
                      className="chip-x"
                      aria-label={`Remove ${a.name}`}
                      onClick={() =>
                        setPendingAttachments((prev) =>
                          prev.filter((item) => item.id !== a.id),
                        )
                      }
                    >
                      <CloseIcon />
                    </button>
                  </span>
                ))}
              </div>
            ) : null
          }
          leading={
            onUploadAttachment ? (
              <button
                type="button"
                className="icon-btn"
                data-chat-attach-btn
                disabled={!canAttach}
                aria-label="Attach files"
                title={
                  isRunning
                    ? "Wait for the active response to finish before attaching files"
                    : "Attach files"
                }
                onClick={() => fileRef.current?.click()}
              >
                {uploading ? (
                  <span className="spinner" aria-hidden="true" />
                ) : (
                  <PaperclipIcon />
                )}
              </button>
            ) : null
          }
          textarea={
            <textarea
              ref={inputRef}
              className="chat-composer-input"
              data-chat-composer-input
              rows={2}
              value={text}
              placeholder="Message…"
              onChange={(ev) => {
                const next = ev.target.value;
                setText(next);
                if (draftKey !== "") saveDraft(draftKey, next);
              }}
              onPaste={(ev) => {
                if (!canAttach) return;
                const files = Array.from(ev.clipboardData.files);
                if (files.length === 0) return;
                ev.preventDefault();
                void handleUploadFiles(files);
              }}
              onKeyDown={(ev) => {
                if (
                  shouldSubmitOnKeyDown(
                    {
                      key: ev.key,
                      shiftKey: ev.shiftKey,
                      altKey: ev.altKey,
                      ctrlKey: ev.ctrlKey,
                      metaKey: ev.metaKey,
                      isComposing: ev.nativeEvent.isComposing,
                    },
                    sendKeyRef.current,
                  ) &&
                  !isRunning
                ) {
                  // Wave 3A: the shared shell contract decides whether this
                  // Enter submits (idle send). While running, Stage F owns
                  // the path instead: plain Enter queues, Alt/Ctrl/Cmd+Enter
                  // steers, Shift+Enter newlines.
                  ev.preventDefault();
                  void handleSend();
                  return;
                }
                if (isRunning && ev.key === "Enter") {
                  const action = resolveEnterAction({
                    running: true,
                    shiftKey: ev.shiftKey,
                    altKey: ev.altKey,
                    ctrlKey: ev.ctrlKey,
                    metaKey: ev.metaKey,
                    sendKey: sendKeyRef.current,
                  });
                  if (action.kind !== "none") {
                    ev.preventDefault();
                    if (action.kind === "queue") void handleSend("queue");
                    else if (action.kind === "steer") void handleSend("steer");
                  }
                }
              }}
            />
          }
          voice={
            onToggleAutoSpeak ? (
              <VoiceControls
                compact
                autoSpeak={voiceAutoSpeak}
                onToggleAutoSpeak={onToggleAutoSpeak}
                summarize={voiceSummarize}
                onToggleSummarize={onToggleVoiceSummarize}
                speaking={voiceSpeaking}
                onStopSpeaking={() => onStopSpeaking?.()}
                onTranscript={(t) => setText((cur) => (cur === "" ? t : `${cur} ${t}`))}
                onSendUtterance={(t) => {
                  // Live-bug fix (double input): the hands-free utterance
                  // used to ride `onSend(t, [])` modeless, which while a
                  // turn was running landed as BOTH the optimistic queue
                  // chip AND a server-side steer. Voice always expresses an
                  // explicit mode now: steer while running (hands-free
                  // contract), modeless (fresh turn) when idle. The utterance
                  // text IS the message; nothing else is appended.
                  void onSend(
                    t,
                    [],
                    resolveVoiceSendMode({ intent: undefined, running: isRunning }),
                    // Wave 2B: an active voice call flags the turn; typed
                    // keyboard sends never set this.
                    true,
                  );
                }}
                onError={(m) => onError?.(m)}
                voice={voice}
                voices={voices}
                onChangeVoice={onChangeVoice}
              />
            ) : null
          }
          hint={
            uploading
              ? "Uploading…"
              : isRunning
                ? "Enter to queue · Shift+Enter newline · Alt+Enter to steer"
                : composerSendHint(sendKey)
          }
          actions={
            <>
              {isRunning && (
                <button
                  type="button"
                  className="btn btn-stop btn-icon-text"
                  data-chat-stop
                  onClick={() => void onStop()}
                  title="Stop the active turn"
                >
                  <StopIcon />
                  <span>Stop</span>
                </button>
              )}
              {isRunning && (
                <button
                  type="button"
                  className="btn btn-primary send-btn-primary"
                  data-chat-queue
                  data-chat-queue-next
                  title="Queue as an editable follow-up for the next turn (Enter)"
                  disabled={!canSend}
                  onClick={() => void handleSend("queue")}
                >
                  <span className="send-label">Queue</span>
                </button>
              )}
              {isRunning && (
                <button
                  type="button"
                  className="btn btn-quiet btn-steer"
                  data-chat-steer
                  title="Steer the running turn mid-flight (Alt+Enter)"
                  disabled={!canSend}
                  onClick={() => void handleSend("steer")}
                >
                  Steer
                </button>
              )}
              {!isRunning && (
                <button
                  type="submit"
                  className="send-btn"
                  data-chat-send
                  disabled={!canSend}
                  aria-label="Send"
                  // No onClick on purpose: this submit fires the form's
                  // onSubmit above, which is the one and only send trigger.
                  // onClick + submit would send twice.
                >
                  <ArrowUpIcon />
                </button>
              )}
            </>
          }
        >
          {onUploadAttachment && (
            <input
              ref={fileRef}
              type="file"
              multiple
              hidden
              onChange={(ev) => void handleUploadFiles(ev.target.files)}
            />
          )}

          {dragging && (
            <div className="drop-hint" aria-hidden="true">
              Drop to attach
            </div>
          )}
        </ComposerShell>
      </div>

      {/* Promote to Project Modal */}
      {promoteOpen && (
        <div
          className="chat-modal-backdrop"
          onMouseDown={(ev) => {
            if (ev.target === ev.currentTarget && !promoting) {
              setPromoteOpen(false);
            }
          }}
          onKeyDown={(ev) => {
            if (ev.key === "Escape" && !promoting) {
              setPromoteOpen(false);
            }
          }}
        >
          <div
            className="chat-promote-dialog"
            data-promote-modal
            role="dialog"
            aria-modal="true"
            aria-labelledby="promote-modal-title"
          >
            <div className="chat-promote-head">
              <div className="dialog-title" id="promote-modal-title">
                Promote to Project
              </div>
              <button
                type="button"
                className="icon-btn"
                aria-label="Close modal"
                disabled={promoting}
                onClick={() => setPromoteOpen(false)}
              >
                <CloseIcon />
              </button>
            </div>

            <div className="chat-promote-mode-row">
              <div className="segmented" role="tablist" aria-label="Target project type">
                <button
                  type="button"
                  role="tab"
                  aria-selected={promoteMode === "existing"}
                  className={"seg" + (promoteMode === "existing" ? " on" : "")}
                  data-promote-target="existing"
                  onClick={() => {
                    setPromoteMode("existing");
                    setPromoteError(null);
                  }}
                >
                  Existing Project
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={promoteMode === "new"}
                  className={"seg" + (promoteMode === "new" ? " on" : "")}
                  data-promote-target="new"
                  onClick={() => {
                    setPromoteMode("new");
                    setPromoteError(null);
                  }}
                >
                  New Local Directory
                </button>
              </div>
            </div>

            {promoteMode === "existing" ? (
              <div className="field">
                <label className="label" htmlFor="promote-existing-project">
                  Project
                </label>
                {activeProjects.length === 0 ? (
                  <div className="chat-promote-note">
                    No active projects found. Switch to New Local Directory to
                    create one.
                  </div>
                ) : (
                  <select
                    id="promote-existing-project"
                    className="input"
                    data-promote-project-select
                    value={promoteProjectId}
                    onChange={(ev) => setPromoteProjectId(ev.target.value)}
                  >
                    {activeProjects.map((p) => (
                      <option key={p.id} value={p.id}>
                        {projectDisplayName(p)} — {p.path}
                      </option>
                    ))}
                  </select>
                )}
              </div>
            ) : (
              <>
                <div className="field">
                  <label className="label" htmlFor="promote-project-path">
                    Local Directory Path
                  </label>
                  <input
                    id="promote-project-path"
                    className="input mono"
                    data-promote-project-path
                    placeholder="/home/dev/src/my-project"
                    value={promotePath}
                    onChange={(ev) => setPromotePath(ev.target.value)}
                  />
                  <span className="chat-promote-note">
                    Filesystem paths are validated by the Workbench server on
                    the target host.
                  </span>
                </div>
                <div className="field">
                  <label className="label" htmlFor="promote-project-name">
                    Project Name (optional)
                  </label>
                  <input
                    id="promote-project-name"
                    className="input"
                    data-promote-project-name
                    placeholder="Derived from directory name"
                    value={promoteName}
                    onChange={(ev) => setPromoteName(ev.target.value)}
                  />
                </div>
              </>
            )}

            <div className="field">
              <label className="label" htmlFor="promote-title">
                Title
              </label>
              <input
                id="promote-title"
                className="input"
                data-promote-title
                value={promoteTitle}
                onChange={(ev) => setPromoteTitle(ev.target.value)}
              />
            </div>

            <div className="field">
              <label className="label" htmlFor="promote-branch">
                Branch (optional)
              </label>
              <input
                id="promote-branch"
                className="input mono"
                data-promote-branch
                placeholder="feat/from-chat"
                value={promoteBranch}
                onChange={(ev) => setPromoteBranch(ev.target.value)}
              />
            </div>

            <div className="field">
              <label className="label" htmlFor="promote-brief">
                Brief / Context Seed
              </label>
              <textarea
                id="promote-brief"
                className="input chat-promote-brief"
                data-promote-brief
                value={promoteBrief}
                onChange={(ev) => setPromoteBrief(ev.target.value)}
              />
            </div>

            <label className="chat-promote-check">
              <input
                type="checkbox"
                data-promote-start-turn
                checked={promoteStartTurn}
                onChange={(ev) => setPromoteStartTurn(ev.target.checked)}
              />
              <span>Start agent turn immediately</span>
            </label>

            {promoteError !== null && (
              <div className="banner" role="alert" data-promote-error>
                <span className="banner-text chat-promote-error-text">
                  {promoteError}
                </span>
              </div>
            )}

            <div className="btn-row">
              <button
                type="button"
                className="btn-ghost"
                data-promote-cancel
                disabled={promoting}
                onClick={() => setPromoteOpen(false)}
              >
                Cancel
              </button>
              <button
                type="button"
                className="btn"
                data-promote-submit-design
                disabled={promoting}
                onClick={() => void submitPromote("design")}
              >
                {promoting ? "Promoting…" : "Promote & Open in Design"}
              </button>
              <button
                type="button"
                className="btn btn-primary"
                data-promote-submit
                disabled={promoting}
                onClick={() => void submitPromote("projects")}
              >
                {promoting ? "Promoting…" : "Promote to Project →"}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
