// CustomWidgetHost — sandboxed custom shareable widget host + creator/import/export
// modal for the Right-Hand Pop-Out Sidebar (Track U2).
//
// SECURITY MANDATE:
//   - Custom widget HTML is rendered ONLY inside <iframe sandbox="allow-scripts" srcDoc={...} />
//     — NEVER `allow-same-origin`!
//   - Strict CSP meta tag is ALWAYS injected at the head of srcDoc:
//     `default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data: blob:; font-src data:;`
//   - Read-only subscribed data is pushed via `postMessage({ type: 'wb:widget:data', topic, payload }, '*')`.
//   - Inbound `{ type: 'wb:widget:navigate', threadId }` messages are validated against
//     ev.source, strict threadId syntax, and known threads before navigating.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { ScheduledTask, Thread, ThreadPullsResponse } from "./api";
import type { ThreadLiveStatus } from "./liveStore";
import type { TomteRecord } from "./modesApi";
import { writeClipboard } from "./clipboard";
import {
  clampWidgetHeight,
  DEFAULT_WIDGET_HEIGHT_PX,
  MAX_WIDGET_HEIGHT_PX,
  MIN_WIDGET_HEIGHT_PX,
  parseWidgetImportBundle,
  WIDGET_SUBSCRIPTION_TOPICS,
  widgetsApi,
  type CreateRailWidgetRequest,
  type ExportedWidgetBundle,
  type LanesCapacityResponse,
  type RailWidget,
  type WidgetSubscriptionTopic,
} from "./widgetsApi";
import type { VoiceStatus } from "./voiceApi";

export const WIDGET_IFRAME_SANDBOX = "allow-scripts";
export const WIDGET_CSP =
  "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data: blob:; font-src data:;";

const ALLOWED_THREAD_ID_RE = /^[a-zA-Z0-9_.:-]{1,128}$/;

export interface WidgetBridgeSnapshot {
  lanes: LanesCapacityResponse | null;
  threads: Record<string, Thread[]>;
  live: Record<string, ThreadLiveStatus | undefined>;
  tomtes: TomteRecord[];
  threadPulls: Record<string, ThreadPullsResponse | undefined>;
  scheduledTasks: Record<string, ScheduledTask[] | undefined>;
  selectedThreadId: string | null;
  voiceStatus: VoiceStatus | null;
}

export interface ValidatedNavigateMessage {
  type: "wb:widget:navigate";
  threadId: string;
}

/**
 * Wrap custom widget HTML in a strict CSP document. Strips any pre-existing
 * CSP meta tags so an author cannot relax the sandbox policy.
 */
export function wrapWidgetHtml(rawHtml: string, title = "Widget"): string {
  const sanitizedTitle = title.replace(/[<>&"]/g, "");
  const cspMeta = `<meta http-equiv="Content-Security-Policy" content="${WIDGET_CSP}" />`;
  const baseStyle = `<style>*,*::before,*::after{box-sizing:border-box}html,body{margin:0;padding:0;background:transparent;color:#e6f1ee;font:12px/1.4 ui-sans-serif,system-ui,-apple-system,sans-serif;overflow-x:hidden}</style>`;
  const stripped = rawHtml.replace(
    /<meta\b[^>]*http-equiv\s*=\s*["']?content-security-policy["']?[^>]*>/gi,
    "",
  );

  if (/<head\b[^>]*>/i.test(stripped)) {
    return stripped.replace(
      /<head\b[^>]*>/i,
      (match) => `${match}\n<meta charset="utf-8" />\n${cspMeta}\n${baseStyle}`,
    );
  }
  if (/<html\b[^>]*>/i.test(stripped)) {
    return stripped.replace(
      /<html\b[^>]*>/i,
      (match) =>
        `${match}\n<head><meta charset="utf-8" /><title>${sanitizedTitle}</title>${cspMeta}${baseStyle}</head>`,
    );
  }
  return `<!doctype html><html><head><meta charset="utf-8" /><title>${sanitizedTitle}</title>${cspMeta}${baseStyle}</head><body>${stripped}</body></html>`;
}

/**
 * Validate an inbound `postMessage` payload from a sandboxed widget iframe.
 * Rejects malformed payloads, invalid characters, or unknown thread ids.
 */
export function validateWidgetInboundMessage(
  data: unknown,
  knownThreadIds?: ReadonlySet<string>,
): ValidatedNavigateMessage | null {
  if (!data || typeof data !== "object" || Array.isArray(data)) return null;
  const msg = data as Record<string, unknown>;
  if (msg.type !== "wb:widget:navigate") return null;
  if (typeof msg.threadId !== "string") return null;
  const threadId = msg.threadId.trim();
  if (!ALLOWED_THREAD_ID_RE.test(threadId)) return null;
  if (knownThreadIds && !knownThreadIds.has(threadId)) return null;
  return { type: "wb:widget:navigate", threadId };
}

/**
 * Build sanitized, read-only topic payloads restricted strictly to the
 * widget's declared `subscriptions`.
 */
export function buildWidgetTopicPayloads(
  subscriptions: readonly WidgetSubscriptionTopic[],
  snapshot: WidgetBridgeSnapshot,
): Array<{ topic: WidgetSubscriptionTopic; payload: unknown }> {
  const result: Array<{ topic: WidgetSubscriptionTopic; payload: unknown }> = [];
  const seen = new Set<string>();

  for (const topic of subscriptions) {
    if (seen.has(topic)) continue;
    seen.add(topic);
    switch (topic) {
      case "lanes": {
        result.push({
          topic: "lanes",
          payload: snapshot.lanes
            ? {
                total_used: snapshot.lanes.total_used,
                total_max: snapshot.lanes.total_max,
                fleet_tok_s: snapshot.lanes.fleet_tok_s ?? 0,
                updated_at: snapshot.lanes.updated_at,
                lanes: snapshot.lanes.lanes.map((l) => ({
                  id: l.id,
                  card: l.card,
                  state: l.state,
                  used_slots: l.used_slots,
                  max_slots: l.max_slots,
                  telemetry: l.telemetry ?? null,
                })),
              }
            : null,
        });
        break;
      }
      case "active_threads":
      case "threads": {
        const flat = Object.values(snapshot.threads)
          .flat()
          .filter((t) => !t.archived_at)
          .slice(0, 60)
          .map((t) => ({
            id: t.id,
            project_id: t.project_id,
            title: t.title,
            kind: t.kind ?? "project",
            working: Boolean(snapshot.live[t.id]?.session),
            held: Boolean(snapshot.live[t.id]?.held),
            model_override: t.model_override ?? null,
          }));
        result.push({ topic, payload: flat });
        break;
      }
      case "tomtes": {
        result.push({
          topic: "tomtes",
          payload: snapshot.tomtes.map((t) => ({
            id: t.id,
            name: t.name,
            role: t.role,
            mood: t.mood,
            paused: t.paused,
            thread_id: t.thread_id,
            pending_holds: t.pending_holds,
            pending_questions: t.pending_questions,
          })),
        });
        break;
      }
      case "prs":
      case "pulls": {
        const prs = Object.values(snapshot.threadPulls)
          .flatMap((r) => r?.pulls ?? [])
          .filter((p) => !p.merged && p.pr_state === "open")
          .slice(0, 20)
          .map((p) => ({
            id: p.id,
            thread_id: p.thread_id,
            number: p.number,
            title: p.title,
            ci_state: p.ci_state,
            watch_state: p.watch_state,
          }));
        result.push({ topic, payload: prs });
        break;
      }
      case "schedules": {
        const scheds = Object.values(snapshot.scheduledTasks)
          .flatMap((list) => list ?? [])
          .filter((s) => s.enabled)
          .slice(0, 20)
          .map((s) => ({
            id: s.id,
            title: s.title,
            schedule_type: s.schedule_type,
            next_run_at: s.next_run_at ?? null,
            bound_thread_id: s.bound_thread_id ?? null,
          }));
        result.push({ topic: "schedules", payload: scheds });
        break;
      }
      case "loops": {
        const activeLoops = snapshot.tomtes
          .filter((t) => Boolean(t.active_loop))
          .map((t) => ({
            tomte_id: t.id,
            tomte_name: t.name,
            thread_id: t.thread_id,
            ...t.active_loop,
          }));
        result.push({ topic: "loops", payload: activeLoops });
        break;
      }
      case "voice": {
        result.push({
          topic: "voice",
          payload: snapshot.voiceStatus
            ? {
                available: snapshot.voiceStatus.available,
                reason: snapshot.voiceStatus.reason ?? null,
                latency_ms: snapshot.voiceStatus.latency_ms ?? null,
                provider: snapshot.voiceStatus.provider ?? null,
                stt_loaded: snapshot.voiceStatus.stt_loaded ?? false,
                tts_loaded: snapshot.voiceStatus.tts_loaded ?? false,
                tts_backend: snapshot.voiceStatus.tts_backend ?? null,
              }
            : null,
        });
        break;
      }
      case "selected_thread": {
        result.push({
          topic: "selected_thread",
          payload: snapshot.selectedThreadId
            ? { thread_id: snapshot.selectedThreadId }
            : null,
        });
        break;
      }
      default:
        break;
    }
  }
  return result;
}

export function buildWidgetExportJson(widget: RailWidget): ExportedWidgetBundle {
  return {
    schema_version: 1,
    name: widget.name,
    description: widget.description,
    ...(widget.author ? { author: widget.author } : {}),
    ...(widget.version ? { version: widget.version } : {}),
    ...(widget.icon ? { icon: widget.icon } : {}),
    height_px: clampWidgetHeight(widget.height_px),
    subscriptions: widget.subscriptions,
    html: widget.html,
  };
}

export const STARTER_WIDGET_HTML = `<div style="padding:10px 12px;border-radius:8px;background:rgba(49,224,163,0.08);border:1px solid rgba(49,224,163,0.25);">
  <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:6px;">
    <strong style="font-size:11px;letter-spacing:0.06em;text-transform:uppercase;color:#31e0a3;">Fleet Pulse</strong>
    <span id="tps" style="font-family:monospace;font-variant-numeric:tabular-nums;font-size:12px;">-- tok/s</span>
  </div>
  <div id="threads" style="font-size:11px;color:#98ada8;">Waiting for data…</div>
</div>
<script>
  window.addEventListener("message", (ev) => {
    const msg = ev.data;
    if (!msg || msg.type !== "wb:widget:data") return;
    if (msg.topic === "lanes" && msg.payload) {
      document.getElementById("tps").textContent = Math.round(msg.payload.fleet_tok_s || 0) + " tok/s (" + msg.payload.total_used + "/" + msg.payload.total_max + ")";
    }
    if (msg.topic === "active_threads" && Array.isArray(msg.payload)) {
      const live = msg.payload.filter((t) => t.working);
      const box = document.getElementById("threads");
      box.innerHTML = "";
      if (live.length === 0) { box.textContent = "All threads idle"; return; }
      for (const t of live.slice(0, 4)) {
        const btn = document.createElement("button");
        btn.textContent = "Jump: " + t.title;
        btn.style.cssText = "display:block;width:100%;text-align:left;margin-top:4px;padding:4px 6px;border-radius:5px;border:1px solid rgba(255,255,255,0.1);background:rgba(255,255,255,0.04);color:#e6f1ee;cursor:pointer;font-size:11px;";
        btn.onclick = () => parent.postMessage({ type: "wb:widget:navigate", threadId: t.id }, "*");
        box.appendChild(btn);
      }
    }
  });
</script>`;

export const AGENT_WIDGET_PROMPT = `Create a compact Workbench Right-Rail Widget as a .wb-widget.json file.

Contract:
- Format: JSON object with fields:
  {
    "schema_version": 1,
    "name": "Short Widget Title",
    "description": "One-line summary",
    "author": "agent",
    "version": "1.0.0",
    "height_px": 180, // integer clamped to 80..420
    "subscriptions": ["lanes", "active_threads"], // subset of: lanes, active_threads, prs, voice, schedules
    "html": "<div ...>...</div><script>...</script>"
  }
- Security / CSP inside the iframe (sandbox="allow-scripts", NO network, NO same-origin):
  default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data: blob:; font-src data:;
- Live Data Bridge:
  Listen to window.addEventListener("message", (ev) => { ... }) for:
  { type: "wb:widget:data", topic: "<topic>", payload: <read-only JSON> }
- Navigation:
  To jump to a thread, call:
  window.parent.postMessage({ type: "wb:widget:navigate", threadId: "<id>" }, "*");
- Aesthetic: compact, high-signal, dark-instrument clarity, tabular-nums, no vertical sprawl.`;

// -----------------------------------------------------------------------------
// Sandboxed Host Card
// -----------------------------------------------------------------------------

export function CustomWidgetHost({
  widget,
  snapshot,
  knownThreadIds,
  onNavigateThread,
  onEdit,
  onDelete,
  onExport,
}: {
  widget: RailWidget;
  snapshot: WidgetBridgeSnapshot;
  knownThreadIds: ReadonlySet<string>;
  onNavigateThread: (threadId: string) => void;
  onEdit: (widget: RailWidget) => void;
  onDelete: (widgetId: string) => Promise<void>;
  onExport: (widget: RailWidget) => Promise<void>;
}) {
  const iframeRef = useRef<HTMLIFrameElement | null>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [deleting, setDeleting] = useState(false);

  const wrappedHtml = useMemo(
    () => wrapWidgetHtml(widget.html, widget.name),
    [widget.html, widget.name],
  );
  const boundedHeight = clampWidgetHeight(widget.height_px);

  const pushSubscribedData = useCallback(() => {
    const win = iframeRef.current?.contentWindow;
    if (!win) return;
    const packets = buildWidgetTopicPayloads(widget.subscriptions, snapshot);
    for (const pkt of packets) {
      win.postMessage(
        { type: "wb:widget:data", topic: pkt.topic, payload: pkt.payload },
        "*",
      );
    }
  }, [widget.subscriptions, snapshot]);

  useEffect(() => {
    pushSubscribedData();
  }, [pushSubscribedData]);

  useEffect(() => {
    const onMsg = (ev: MessageEvent): void => {
      if (ev.source !== iframeRef.current?.contentWindow) return;
      const valid = validateWidgetInboundMessage(ev.data, knownThreadIds);
      if (valid) {
        onNavigateThread(valid.threadId);
      }
    };
    window.addEventListener("message", onMsg);
    return () => window.removeEventListener("message", onMsg);
  }, [knownThreadIds, onNavigateThread]);

  return (
    <section
      className="rr-widget rr-custom-widget"
      data-rail-widget={`custom:${widget.id}`}
      data-custom-widget-id={widget.id}
      aria-label={widget.name}
    >
      <div className="rr-widget-head">
        <span className="rr-widget-title" title={widget.description || widget.name}>
          {widget.icon ? <span className="rr-widget-icon">{widget.icon}</span> : null}
          {widget.name}
        </span>
        <span className="rr-custom-actions">
          <button
            type="button"
            className="rr-mini-btn"
            data-widget-export={widget.id}
            title="Export .wb-widget.json"
            onClick={() => void onExport(widget)}
          >
            Export
          </button>
          <button
            type="button"
            className="rr-mini-btn"
            data-widget-edit={widget.id}
            title="Edit widget"
            onClick={() => onEdit(widget)}
          >
            Edit
          </button>
          {confirmDelete ? (
            <button
              type="button"
              className="rr-mini-btn rr-mini-danger"
              data-widget-delete-confirm={widget.id}
              disabled={deleting}
              onClick={() => {
                setDeleting(true);
                void onDelete(widget.id).finally(() => {
                  setDeleting(false);
                  setConfirmDelete(false);
                });
              }}
            >
              Confirm
            </button>
          ) : (
            <button
              type="button"
              className="rr-mini-btn"
              data-widget-delete={widget.id}
              title="Delete widget"
              onClick={() => setConfirmDelete(true)}
            >
              ×
            </button>
          )}
        </span>
      </div>

      <iframe
        ref={iframeRef}
        className="rr-custom-frame"
        title={`Custom widget: ${widget.name}`}
        sandbox={WIDGET_IFRAME_SANDBOX}
        srcDoc={wrappedHtml}
        style={{ height: `${boundedHeight}px` }}
        onLoad={pushSubscribedData}
      />
    </section>
  );
}

// -----------------------------------------------------------------------------
// New / Edit / Agent-Generate / Import Widget Modal
// -----------------------------------------------------------------------------

export function WidgetBuilderModal({
  initialWidget,
  initialMode = "build",
  onClose,
  onSave,
  onImport,
}: {
  initialWidget: RailWidget | null;
  initialMode?: "build" | "agent" | "import";
  onClose: () => void;
  onSave: (
    payload: CreateRailWidgetRequest,
    editingId: string | null,
  ) => Promise<void>;
  onImport: (bundle: ExportedWidgetBundle) => Promise<void>;
}) {
  const [tab, setTab] = useState<"build" | "agent" | "import">(
    initialWidget ? "build" : initialMode,
  );
  const [name, setName] = useState(initialWidget?.name ?? "Fleet Pulse");
  const [description, setDescription] = useState(
    initialWidget?.description ?? "Compact live tok/s & active threads widget",
  );
  const [heightPx, setHeightPx] = useState<number>(
    clampWidgetHeight(initialWidget?.height_px ?? DEFAULT_WIDGET_HEIGHT_PX),
  );
  const [subscriptions, setSubscriptions] = useState<WidgetSubscriptionTopic[]>(
    initialWidget?.subscriptions ?? ["lanes", "active_threads"],
  );
  const [html, setHtml] = useState(initialWidget?.html ?? STARTER_WIDGET_HTML);
  const [importJson, setImportJson] = useState("");
  const [copiedPrompt, setCopiedPrompt] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const toggleSub = (topic: WidgetSubscriptionTopic): void => {
    setSubscriptions((prev) =>
      prev.includes(topic) ? prev.filter((t) => t !== topic) : [...prev, topic],
    );
  };

  const handleSaveBuild = async (): Promise<void> => {
    const trimmedName = name.trim();
    if (!trimmedName) {
      setError("Widget name is required.");
      return;
    }
    if (!html.trim()) {
      setError("Widget HTML cannot be empty.");
      return;
    }
    setSaving(true);
    setError(null);
    try {
      await onSave(
        {
          name: trimmedName,
          description: description.trim(),
          height_px: clampWidgetHeight(heightPx),
          subscriptions,
          html,
        },
        initialWidget?.id ?? null,
      );
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to save widget");
    } finally {
      setSaving(false);
    }
  };

  const handleImportSubmit = async (rawText: string): Promise<void> => {
    setSaving(true);
    setError(null);
    try {
      const bundle = parseWidgetImportBundle(rawText);
      await onImport(bundle);
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to import widget");
    } finally {
      setSaving(false);
    }
  };

  const handleCopyPrompt = async (): Promise<void> => {
    await writeClipboard(AGENT_WIDGET_PROMPT);
    setCopiedPrompt(true);
    window.setTimeout(() => setCopiedPrompt(false), 1800);
  };

  const handleFileChange = (file: File | undefined): void => {
    if (!file) return;
    const reader = new FileReader();
    reader.onload = () => {
      const text = typeof reader.result === "string" ? reader.result : "";
      setImportJson(text);
    };
    reader.readAsText(file);
  };

  return (
    <div
      className="dialog-backdrop"
      data-widget-modal-backdrop
      onMouseDown={(ev) => {
        if (ev.target === ev.currentTarget) onClose();
      }}
      onKeyDown={(ev) => {
        if (ev.key === "Escape") onClose();
      }}
    >
      <div
        className="dialog rr-modal"
        role="dialog"
        aria-label={initialWidget ? "Edit custom widget" : "New custom widget"}
        data-widget-builder-modal
        onClick={(ev) => ev.stopPropagation()}
      >
        <div className="rr-modal-head">
          <div className="dialog-title">
            {initialWidget ? `Edit: ${initialWidget.name}` : "Custom Rail Widget"}
          </div>
          <button
            type="button"
            className="icon-btn"
            aria-label="close widget builder"
            onClick={onClose}
          >
            ×
          </button>
        </div>

        {!initialWidget && (
          <div className="rr-modal-tabs" role="tablist">
            <button
              type="button"
              role="tab"
              aria-selected={tab === "build"}
              className={"rr-modal-tab" + (tab === "build" ? " active" : "")}
              onClick={() => {
                setTab("build");
                setError(null);
              }}
            >
              HTML Builder
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={tab === "agent"}
              className={"rr-modal-tab" + (tab === "agent" ? " active" : "")}
              onClick={() => {
                setTab("agent");
                setError(null);
              }}
            >
              Create with Agent
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={tab === "import"}
              className={"rr-modal-tab" + (tab === "import" ? " active" : "")}
              onClick={() => {
                setTab("import");
                setError(null);
              }}
            >
              Import JSON
            </button>
          </div>
        )}

        {error && <div className="rr-inline-err">{error}</div>}

        {tab === "build" && (
          <div className="rr-modal-form">
            <label className="rr-field">
              <span>Name</span>
              <input
                type="text"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="Widget title"
              />
            </label>
            <label className="rr-field">
              <span>Description</span>
              <input
                type="text"
                value={description}
                onChange={(e) => setDescription(e.target.value)}
                placeholder="One-line description"
              />
            </label>
            <label className="rr-field">
              <span>Height ({heightPx}px, bounded {MIN_WIDGET_HEIGHT_PX}–{MAX_WIDGET_HEIGHT_PX}px)</span>
              <input
                type="range"
                min={MIN_WIDGET_HEIGHT_PX}
                max={MAX_WIDGET_HEIGHT_PX}
                value={heightPx}
                onChange={(e) => setHeightPx(clampWidgetHeight(Number(e.target.value)))}
              />
            </label>
            <div className="rr-field">
              <span>Read-only subscriptions</span>
              <div className="rr-subs-grid">
                {WIDGET_SUBSCRIPTION_TOPICS.map((topic) => (
                  <label key={topic} className="rr-sub-chip">
                    <input
                      type="checkbox"
                      checked={subscriptions.includes(topic)}
                      onChange={() => toggleSub(topic)}
                    />
                    <span>{topic}</span>
                  </label>
                ))}
              </div>
            </div>
            <label className="rr-field">
              <span>HTML / CSS / JS (runs inside CSP sandbox, zero same-origin)</span>
              <textarea
                rows={8}
                className="rr-code-area"
                value={html}
                onChange={(e) => setHtml(e.target.value)}
              />
            </label>
            <div className="rr-modal-actions">
              <button type="button" className="btn-ghost" onClick={onClose}>
                Cancel
              </button>
              <button
                type="button"
                className="btn"
                disabled={saving}
                onClick={() => void handleSaveBuild()}
              >
                {saving ? "Saving…" : initialWidget ? "Save changes" : "Create widget"}
              </button>
            </div>
          </div>
        )}

        {tab === "agent" && (
          <div className="rr-modal-form">
            <p className="rr-modal-hint">
              Copy this spec to any agent, then paste its generated{" "}
              <code>.wb-widget.json</code> below to install directly into your rail.
            </p>
            <div className="rr-prompt-box">
              <pre className="rr-prompt-pre">{AGENT_WIDGET_PROMPT}</pre>
              <button
                type="button"
                className="btn-mini"
                onClick={() => void handleCopyPrompt()}
              >
                {copiedPrompt ? "Copied!" : "Copy Agent Prompt"}
              </button>
            </div>
            <label className="rr-field">
              <span>Paste agent-generated .wb-widget.json</span>
              <textarea
                rows={7}
                className="rr-code-area"
                value={importJson}
                onChange={(e) => setImportJson(e.target.value)}
                placeholder='{ "schema_version": 1, "name": "...", "height_px": 160, "subscriptions": ["lanes"], "html": "..." }'
              />
            </label>
            <div className="rr-modal-actions">
              <button type="button" className="btn-ghost" onClick={onClose}>
                Cancel
              </button>
              <button
                type="button"
                className="btn"
                disabled={saving || !importJson.trim()}
                onClick={() => void handleImportSubmit(importJson)}
              >
                {saving ? "Installing…" : "Install Widget"}
              </button>
            </div>
          </div>
        )}

        {tab === "import" && (
          <div className="rr-modal-form">
            <label className="rr-field">
              <span>Choose .wb-widget.json file</span>
              <input
                type="file"
                accept=".json,.wb-widget.json,application/json"
                onChange={(e) => handleFileChange(e.target.files?.[0])}
              />
            </label>
            <label className="rr-field">
              <span>Or paste .wb-widget.json contents</span>
              <textarea
                rows={8}
                className="rr-code-area"
                value={importJson}
                onChange={(e) => setImportJson(e.target.value)}
                placeholder='{ "name": "...", "height_px": 180, "subscriptions": ["lanes"], "html": "..." }'
              />
            </label>
            <div className="rr-modal-actions">
              <button type="button" className="btn-ghost" onClick={onClose}>
                Cancel
              </button>
              <button
                type="button"
                className="btn"
                disabled={saving || !importJson.trim()}
                onClick={() => void handleImportSubmit(importJson)}
              >
                {saving ? "Importing…" : "Import Widget"}
              </button>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

// Re-export widgetsApi for convenience
export { widgetsApi };
