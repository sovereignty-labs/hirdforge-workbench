// P20 (D50) — Collaborative inline browser side panel.
// Streams live CDP JPEG screencast frames over WebSocket and proxies human
// mouse, wheel, and keyboard input directly back to the thread-bound Chromium
// tab with explicit agent <-> human control handoff.
import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type MouseEvent as ReactMouseEvent,
  type WheelEvent as ReactWheelEvent,
} from "react";
import {
  api,
  type PreviewStatusResponse,
  type PreviewTabSummary,
} from "./api";

interface StreamEnvelope {
  type: "frame" | "state" | "error";
  tab?: PreviewTabSummary;
  data?: string;
  width?: number;
  height?: number;
  timestamp?: string;
  error?: string;
}

function mouseButtonName(btn: number): "left" | "middle" | "right" {
  if (btn === 2) return "right";
  if (btn === 1) return "middle";
  return "left";
}

function modifiersBitmask(e: {
  altKey: boolean;
  ctrlKey: boolean;
  metaKey: boolean;
  shiftKey: boolean;
}): number {
  let m = 0;
  if (e.altKey) m |= 1;
  if (e.ctrlKey) m |= 2;
  if (e.metaKey) m |= 4;
  if (e.shiftKey) m |= 8;
  return m;
}

function tabLabel(tab: PreviewTabSummary): string {
  if (tab.title && tab.title.trim()) {
    return tab.title.trim().slice(0, 28);
  }
  try {
    const u = new URL(tab.url);
    return (u.host || tab.url).slice(0, 28);
  } catch {
    return tab.url === "about:blank" ? "New tab" : tab.url.slice(0, 28);
  }
}

export function PreviewPanel({
  threadId,
  status,
  onStatusChange,
  onError,
}: {
  threadId: string;
  status: PreviewStatusResponse | null;
  onStatusChange: (next: PreviewStatusResponse) => void;
  onError: (msg: string) => void;
}) {
  const [selectedTabId, setSelectedTabId] = useState<string>("");
  const [urlDraft, setUrlDraft] = useState<string>("");
  const [newTabUrl, setNewTabUrl] = useState<string>("http://127.0.0.1:");
  const [newTabProfile, setNewTabProfile] = useState<string>("default");
  const [busy, setBusy] = useState<boolean>(false);
  const [frameSrc, setFrameSrc] = useState<string>("");
  const [frameSize, setFrameSize] = useState<{ width: number; height: number }>({
    width: 1280,
    height: 800,
  });
  const [liveTab, setLiveTab] = useState<PreviewTabSummary | null>(null);
  const [wsConnected, setWsConnected] = useState<boolean>(false);
  const [promptDraft, setPromptDraft] = useState<string>("");

  const wsRef = useRef<WebSocket | null>(null);
  const imgRef = useRef<HTMLImageElement | null>(null);
  const stageRef = useRef<HTMLDivElement | null>(null);
  const lastMoveSentRef = useRef<number>(0);

  const tabs = status?.tabs ?? [];
  const activeTab: PreviewTabSummary | null = useMemo(() => {
    if (tabs.length === 0) return null;
    const picked =
      tabs.find((t) => t.tab_id === selectedTabId) ??
      tabs.find((t) => t.tab_id === status?.active_tab_id) ??
      tabs[tabs.length - 1];
    if (liveTab && picked && liveTab.tab_id === picked.tab_id) {
      return liveTab;
    }
    return picked ?? null;
  }, [tabs, selectedTabId, status?.active_tab_id, liveTab]);

  // Keep selectedTabId synced when tabs open or close.
  useEffect(() => {
    if (tabs.length === 0) {
      setSelectedTabId("");
      setLiveTab(null);
      setFrameSrc("");
      return;
    }
    if (!tabs.some((t) => t.tab_id === selectedTabId)) {
      setSelectedTabId(status?.active_tab_id || tabs[tabs.length - 1].tab_id);
    }
  }, [tabs, selectedTabId, status?.active_tab_id]);

  // Keep URL bar synced with the active tab's current URL (unless focused).
  useEffect(() => {
    if (activeTab) {
      setUrlDraft(activeTab.url);
      setFrameSize({
        width: activeTab.viewport.width || 1280,
        height: activeTab.viewport.height || 800,
      });
    }
  }, [activeTab?.tab_id, activeTab?.url, activeTab?.viewport.width, activeTab?.viewport.height]);

  useEffect(() => {
    if (activeTab?.dialog?.default_prompt !== undefined) {
      setPromptDraft(activeTab.dialog.default_prompt);
    }
  }, [activeTab?.dialog?.message, activeTab?.dialog?.default_prompt]);

  // Connect WebSocket screencast stream for the active tab.
  useEffect(() => {
    const tabId = activeTab?.tab_id;
    if (!tabId) {
      wsRef.current?.close();
      wsRef.current = null;
      setWsConnected(false);
      return;
    }
    let cancelled = false;
    let reconnectTimer: number | null = null;
    setFrameSrc("");

    const connect = () => {
      if (cancelled) return;
      const ws = new WebSocket(api.previewStreamUrl(threadId, tabId));
      wsRef.current = ws;
      ws.onopen = () => {
        if (!cancelled) setWsConnected(true);
      };
      ws.onmessage = (ev) => {
        if (cancelled) return;
        try {
          const msg = JSON.parse(String(ev.data)) as StreamEnvelope;
          if (msg.type === "frame" && msg.data) {
            setFrameSrc(`data:image/jpeg;base64,${msg.data}`);
            if (msg.width && msg.height) {
              setFrameSize({ width: msg.width, height: msg.height });
            }
          } else if (msg.type === "state" && msg.tab) {
            setLiveTab(msg.tab);
          } else if (msg.type === "error" && msg.error) {
            onError(msg.error);
          }
        } catch {
          // ignore malformed frames
        }
      };
      ws.onclose = () => {
        if (cancelled) return;
        setWsConnected(false);
        reconnectTimer = window.setTimeout(connect, 1200);
      };
    };

    connect();
    return () => {
      cancelled = true;
      if (reconnectTimer !== null) window.clearTimeout(reconnectTimer);
      wsRef.current?.close();
      wsRef.current = null;
      setWsConnected(false);
    };
  }, [threadId, activeTab?.tab_id, onError]);

  const sendInput = useCallback((payload: Record<string, unknown>) => {
    const ws = wsRef.current;
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify(payload));
    }
  }, []);

  const toRemoteCoords = useCallback(
    (e: ReactMouseEvent | ReactWheelEvent): { x: number; y: number } | null => {
      const img = imgRef.current;
      if (!img) return null;
      const rect = img.getBoundingClientRect();
      if (rect.width <= 0 || rect.height <= 0) return null;
      const rx = ((e.clientX - rect.left) / rect.width) * frameSize.width;
      const ry = ((e.clientY - rect.top) / rect.height) * frameSize.height;
      return {
        x: Math.max(0, Math.min(frameSize.width, Math.round(rx))),
        y: Math.max(0, Math.min(frameSize.height, Math.round(ry))),
      };
    },
    [frameSize.width, frameSize.height],
  );

  const handleOpenTab = async (urlOverride?: string) => {
    setBusy(true);
    try {
      const target = (urlOverride ?? newTabUrl).trim();
      const normalized =
        target === "http://127.0.0.1:" || target === "" ? "about:blank" : target;
      const res = await api.openPreviewTab(threadId, {
        url: normalized,
        profile_id: newTabProfile,
        owner: "human",
      });
      onStatusChange(res.status);
      setSelectedTabId(res.tab.tab_id);
      setLiveTab(res.tab);
    } catch (err) {
      onError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const handleCloseTab = async (tabId: string) => {
    setBusy(true);
    try {
      const next = await api.closePreviewTab(threadId, tabId);
      onStatusChange(next);
    } catch (err) {
      onError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const handleNavigate = async (body: {
    url?: string;
    action?: "back" | "forward" | "reload";
  }) => {
    if (!activeTab) return;
    setBusy(true);
    try {
      const updated = await api.navigatePreviewTab(threadId, activeTab.tab_id, body);
      setLiveTab(updated);
      setUrlDraft(updated.url);
    } catch (err) {
      onError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const handleToggleControl = async () => {
    if (!activeTab) return;
    const nextOwner = activeTab.control.owner === "human" ? "agent" : "human";
    try {
      const updated = await api.controlPreviewTab(
        threadId,
        activeTab.tab_id,
        nextOwner,
      );
      setLiveTab(updated);
    } catch (err) {
      onError(err instanceof Error ? err.message : String(err));
    }
  };

  const handleToggleAppearance = async () => {
    if (!activeTab) return;
    const next = activeTab.appearance === "dark" ? "light" : "dark";
    try {
      const updated = await api.setPreviewAppearance(
        threadId,
        activeTab.tab_id,
        next,
      );
      setLiveTab(updated);
    } catch (err) {
      onError(err instanceof Error ? err.message : String(err));
    }
  };

  const handleDialog = async (action: "accept" | "dismiss") => {
    if (!activeTab) return;
    try {
      const updated = await api.handlePreviewDialog(
        threadId,
        activeTab.tab_id,
        action,
        activeTab.dialog?.type === "prompt" ? promptDraft : undefined,
      );
      setLiveTab(updated);
    } catch (err) {
      onError(err instanceof Error ? err.message : String(err));
    }
  };

  const onStageMouseDown = (e: ReactMouseEvent) => {
    e.preventDefault();
    stageRef.current?.focus();
    const pt = toRemoteCoords(e);
    if (!pt) return;
    sendInput({
      type: "mousePressed",
      x: pt.x,
      y: pt.y,
      button: mouseButtonName(e.button),
      click_count: e.detail || 1,
      modifiers: modifiersBitmask(e),
    });
  };

  const onStageMouseUp = (e: ReactMouseEvent) => {
    e.preventDefault();
    const pt = toRemoteCoords(e);
    if (!pt) return;
    sendInput({
      type: "mouseReleased",
      x: pt.x,
      y: pt.y,
      button: mouseButtonName(e.button),
      click_count: e.detail || 1,
      modifiers: modifiersBitmask(e),
    });
  };

  const onStageMouseMove = (e: ReactMouseEvent) => {
    const now = performance.now();
    if (now - lastMoveSentRef.current < 33) return; // ~30Hz throttle
    lastMoveSentRef.current = now;
    const pt = toRemoteCoords(e);
    if (!pt) return;
    sendInput({
      type: "mouseMoved",
      x: pt.x,
      y: pt.y,
      modifiers: modifiersBitmask(e),
    });
  };

  const onStageWheel = (e: ReactWheelEvent) => {
    const pt = toRemoteCoords(e);
    if (!pt) return;
    sendInput({
      type: "mouseWheel",
      x: pt.x,
      y: pt.y,
      delta_x: e.deltaX,
      delta_y: e.deltaY,
      modifiers: modifiersBitmask(e),
    });
  };

  const onStageKeyDown = (e: ReactKeyboardEvent) => {
    // Allow browser-level DevTools/copy shortcuts to pass only when not focused?
    // When stage is focused, forward keys directly to the remote page.
    e.preventDefault();
    const printable =
      e.key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey ? e.key : "";
    sendInput({
      type: "keyDown",
      key: e.key,
      code: e.code,
      text: printable || (e.key === "Enter" ? "\r" : ""),
      key_code: e.keyCode || 0,
      modifiers: modifiersBitmask(e),
    });
  };

  const onStageKeyUp = (e: ReactKeyboardEvent) => {
    e.preventDefault();
    sendInput({
      type: "keyUp",
      key: e.key,
      code: e.code,
      key_code: e.keyCode || 0,
      modifiers: modifiersBitmask(e),
    });
  };

  const profiles = status?.profiles ?? [
    { id: "default", name: "Default" },
    { id: "incognito", name: "Incognito", incognito: true },
  ];

  return (
    <div className="preview-panel" data-preview-panel>
      {status && !status.available && (
        <div className="preview-notice preview-notice-warn">
          <strong>Chromium unavailable:</strong>{" "}
          {status.chrome_error || "install Chromium or set HIRDFORGE_WORKBENCH_CHROME"}
        </div>
      )}

      {/* Tab strip */}
      <div className="preview-tabbar">
        <div className="preview-tabs" role="tablist">
          {tabs.map((t) => {
            const isSel = activeTab?.tab_id === t.tab_id;
            return (
              <div
                key={t.tab_id}
                role="tab"
                aria-selected={isSel}
                className={"preview-tab" + (isSel ? " active" : "")}
                onClick={() => setSelectedTabId(t.tab_id)}
                title={`${t.title || t.url} (${t.profile_id})`}
              >
                <span
                  className={
                    "preview-owner-dot " +
                    (t.control.owner === "human" ? "owner-human" : "owner-agent")
                  }
                />
                <span className="preview-tab-label">{tabLabel(t)}</span>
                {t.profile_id === "incognito" && (
                  <span className="preview-tag">incog</span>
                )}
                <button
                  type="button"
                  className="preview-tab-close"
                  aria-label="Close tab"
                  onClick={(e) => {
                    e.stopPropagation();
                    void handleCloseTab(t.tab_id);
                  }}
                >
                  ×
                </button>
              </div>
            );
          })}
        </div>
        <div className="preview-new-controls">
          <select
            className="preview-profile-select"
            aria-label="Browser profile"
            value={newTabProfile}
            onChange={(e) => setNewTabProfile(e.target.value)}
          >
            {profiles.map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}
              </option>
            ))}
          </select>
          <button
            type="button"
            className="btn btn-quiet preview-add-btn"
            data-preview-new-tab
            disabled={busy || status?.available === false}
            onClick={() => void handleOpenTab("about:blank")}
            title="Open a new collaborative browser tab"
          >
            + Tab
          </button>
        </div>
      </div>

      {!activeTab ? (
        <div className="preview-empty">
          <div className="preview-empty-title">Collaborative inline browser</div>
          <p className="preview-empty-desc">
            Share a live Chromium session with the agent. Open a local dev server
            or web app, inspect live, and take over anytime to click, scroll, or
            sign in.
          </p>
          <form
            className="preview-empty-form"
            onSubmit={(e) => {
              e.preventDefault();
              void handleOpenTab();
            }}
          >
            <input
              type="text"
              className="preview-url-input"
              value={newTabUrl}
              onChange={(e) => setNewTabUrl(e.target.value)}
              placeholder="http://127.0.0.1:3000"
              aria-label="Initial URL"
            />
            <button
              type="submit"
              className="btn btn-primary"
              data-preview-open-cta
              disabled={busy || status?.available === false}
            >
              {busy ? "Opening…" : "Open browser"}
            </button>
          </form>
        </div>
      ) : (
        <>
          {/* Navigation & control ownership toolbar */}
          <div className="preview-toolbar">
            <div className="preview-nav-btns">
              <button
                type="button"
                className="icon-btn"
                title="Back"
                disabled={busy}
                onClick={() => void handleNavigate({ action: "back" })}
              >
                ←
              </button>
              <button
                type="button"
                className="icon-btn"
                title="Forward"
                disabled={busy}
                onClick={() => void handleNavigate({ action: "forward" })}
              >
                →
              </button>
              <button
                type="button"
                className="icon-btn"
                title="Reload"
                disabled={busy}
                onClick={() => void handleNavigate({ action: "reload" })}
              >
                ↻
              </button>
            </div>
            <form
              className="preview-url-form"
              onSubmit={(e) => {
                e.preventDefault();
                void handleNavigate({ url: urlDraft });
              }}
            >
              <input
                type="text"
                className="preview-url-input mono"
                value={urlDraft}
                onChange={(e) => setUrlDraft(e.target.value)}
                placeholder="https:// or http://127.0.0.1:..."
                aria-label="Address bar"
              />
            </form>
            <button
              type="button"
              className="icon-btn"
              title={`Appearance: ${activeTab.appearance} (click to toggle)`}
              onClick={() => void handleToggleAppearance()}
            >
              {activeTab.appearance === "dark" ? "☾" : "☀"}
            </button>
          </div>

          <div className="preview-control-bar">
            <span
              className={
                "preview-control-pill " +
                (activeTab.control.owner === "human"
                  ? "control-human"
                  : "control-agent")
              }
              data-preview-control-owner={activeTab.control.owner}
            >
              {activeTab.control.owner === "human"
                ? "You have control"
                : "Agent driving"}
            </span>
            <span className="preview-meta mono">
              {frameSize.width}×{frameSize.height} · {activeTab.profile_id}
              {wsConnected ? "" : " · reconnecting…"}
            </span>
            <button
              type="button"
              className="btn btn-quiet preview-control-btn"
              data-preview-control-toggle
              onClick={() => void handleToggleControl()}
            >
              {activeTab.control.owner === "human"
                ? "Hand back to agent"
                : "Take control"}
            </button>
          </div>

          {/* Pending JavaScript dialog */}
          {activeTab.dialog && (
            <div className="preview-dialog-bar" data-preview-dialog>
              <div className="preview-dialog-msg">
                <strong>{activeTab.dialog.type}:</strong> {activeTab.dialog.message}
              </div>
              {activeTab.dialog.type === "prompt" && (
                <input
                  type="text"
                  className="preview-url-input"
                  value={promptDraft}
                  onChange={(e) => setPromptDraft(e.target.value)}
                  placeholder="Prompt response"
                />
              )}
              <div className="preview-dialog-actions">
                <button
                  type="button"
                  className="btn btn-primary"
                  onClick={() => void handleDialog("accept")}
                >
                  Accept
                </button>
                <button
                  type="button"
                  className="btn btn-quiet"
                  onClick={() => void handleDialog("dismiss")}
                >
                  Dismiss
                </button>
              </div>
            </div>
          )}

          {/* Interactive live screencast viewport */}
          <div
            ref={stageRef}
            className="preview-stage"
            tabIndex={0}
            data-preview-stage
            aria-label="Live collaborative browser viewport"
            onMouseDown={onStageMouseDown}
            onMouseUp={onStageMouseUp}
            onMouseMove={onStageMouseMove}
            onWheel={onStageWheel}
            onKeyDown={onStageKeyDown}
            onKeyUp={onStageKeyUp}
            onContextMenu={(e) => e.preventDefault()}
          >
            {frameSrc ? (
              <img
                ref={imgRef}
                src={frameSrc}
                alt={activeTab.title || activeTab.url}
                className="preview-frame"
                draggable={false}
              />
            ) : (
              <div className="preview-loading">Connecting live view…</div>
            )}
          </div>
        </>
      )}
    </div>
  );
}
