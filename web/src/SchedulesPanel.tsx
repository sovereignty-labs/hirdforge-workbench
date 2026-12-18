import { useEffect, useState } from "react";
import {
  api,
  type CreateScheduledTaskResponse,
  type Project,
  type ScheduleSpec,
  type ScheduledTask,
  type ScheduledTaskRun,
  type Thread,
} from "./api";
import { threadDisplayTitle } from "./appShared";

function shortTime(iso: string | null | undefined): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString(undefined, {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

function formatCadence(task: ScheduledTask): string {
  const s = task.schedule;
  if (task.schedule_type === "interval") {
    const ms = s?.everyMs ?? 0;
    if (ms >= 3_600_000 && ms % 3_600_000 === 0) {
      const h = ms / 3_600_000;
      return `Every ${h}h`;
    }
    if (ms >= 60_000) {
      const m = Math.round(ms / 60_000);
      return `Every ${m}m`;
    }
    return `Every ${Math.max(1, Math.round(ms / 1000))}s`;
  }
  if (task.schedule_type === "fixed_time") {
    const days = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
    const wd =
      Array.isArray(s?.weekdays) && s.weekdays.length > 0 && s.weekdays.length < 7
        ? s.weekdays.map((n) => days[n] ?? String(n)).join(", ")
        : "Daily";
    const tz = s?.timezone ? ` ${s.timezone}` : "";
    return `${wd} ${s?.timeOfDay ?? ""}${tz}`.trim();
  }
  return task.signature_configured ? "Webhook (HMAC)" : "Webhook";
}

// --- P13: Project Scheduled Tasks Side Panel --------------------------------

const WEEKDAYS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];

export function SchedulesPanel({
  project,
  currentThread,
  tasks,
  onRefresh,
  onOpenThread,
  onError,
}: {
  project: Project;
  currentThread: Thread | null;
  tasks: ScheduledTask[];
  onRefresh: () => Promise<void>;
  onOpenThread: (threadId: string) => void;
  onError: (message: string) => void;
}) {
  const [creating, setCreating] = useState(false);
  const [title, setTitle] = useState("");
  const [prompt, setPrompt] = useState("");
  const [schedType, setSchedType] = useState<"interval" | "fixed_time" | "webhook">("interval");
  const [everyVal, setEveryVal] = useState("15");
  const [everyUnit, setEveryUnit] = useState<"minutes" | "hours">("minutes");
  const [timeOfDay, setTimeOfDay] = useState("09:00");
  const [weekdays, setWeekdays] = useState<number[]>([]);
  const [timezone, setTimezone] = useState(() => {
    try {
      return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
    } catch {
      return "UTC";
    }
  });
  const [bindCurrent, setBindCurrent] = useState(Boolean(currentThread));
  const [busy, setBusy] = useState(false);
  const [webhookBanner, setWebhookBanner] = useState<{
    title: string;
    url: string;
    notice?: string;
  } | null>(null);
  const [copied, setCopied] = useState(false);
  const [expandedRuns, setExpandedRuns] = useState<Record<string, ScheduledTaskRun[] | "loading">>({});
  const [confirmDeleteId, setConfirmDeleteId] = useState<string | null>(null);

  useEffect(() => {
    setWebhookBanner(null);
    setExpandedRuns({});
    setConfirmDeleteId(null);
  }, [project.id]);

  const toggleWeekday = (d: number): void => {
    setWeekdays((prev) =>
      prev.includes(d) ? prev.filter((x) => x !== d) : [...prev, d].sort((a, b) => a - b),
    );
  };

  const handleCreate = async (ev: React.FormEvent): Promise<void> => {
    ev.preventDefault();
    if (!title.trim() || !prompt.trim() || busy) return;
    let schedule: ScheduleSpec;
    if (schedType === "interval") {
      const n = Number(everyVal);
      if (!Number.isFinite(n) || n <= 0) {
        onError("Interval must be a positive number");
        return;
      }
      const mult = everyUnit === "hours" ? 3_600_000 : 60_000;
      schedule = { type: "interval", everyMs: Math.round(n * mult) };
    } else if (schedType === "fixed_time") {
      schedule = {
        type: "fixed_time",
        timeOfDay: timeOfDay.trim(),
        timezone: timezone.trim() || "UTC",
        ...(weekdays.length > 0 ? { weekdays } : {}),
      };
    } else {
      schedule = { type: "webhook" };
    }

    setBusy(true);
    try {
      const res: CreateScheduledTaskResponse = await api.createScheduledTask(project.id, {
        title: title.trim(),
        prompt: prompt.trim(),
        schedule,
        ...(bindCurrent && currentThread
          ? { bound_thread_id: currentThread.id, bind_to_current_thread: true }
          : { bind_to_current_thread: false }),
        enabled: true,
      });
      if (res.webhook_url || res.webhook_path) {
        const displayUrl =
          res.webhook_url || `${window.location.origin}${res.webhook_path}`;
        setWebhookBanner({
          title: res.scheduled_task.title,
          url: displayUrl,
          notice: res.notice,
        });
        setCopied(false);
      }
      setTitle("");
      setPrompt("");
      setCreating(false);
      await onRefresh();
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const toggleEnabled = async (task: ScheduledTask): Promise<void> => {
    try {
      await api.updateScheduledTask(task.id, { enabled: !task.enabled });
      await onRefresh();
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    }
  };

  const runNow = async (task: ScheduledTask): Promise<void> => {
    try {
      await api.runScheduledTaskNow(task.id);
      await onRefresh();
      if (expandedRuns[task.id]) {
        void loadRuns(task.id);
      }
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    }
  };

  const loadRuns = async (taskId: string): Promise<void> => {
    setExpandedRuns((m) => ({ ...m, [taskId]: "loading" }));
    try {
      const res = await api.listScheduledTaskRuns(taskId);
      setExpandedRuns((m) => ({ ...m, [taskId]: res.runs ?? [] }));
    } catch (e) {
      setExpandedRuns((m) => {
        const next = { ...m };
        delete next[taskId];
        return next;
      });
      onError(e instanceof Error ? e.message : String(e));
    }
  };

  const toggleRuns = (taskId: string): void => {
    if (expandedRuns[taskId] !== undefined) {
      setExpandedRuns((m) => {
        const next = { ...m };
        delete next[taskId];
        return next;
      });
      return;
    }
    void loadRuns(taskId);
  };

  const deleteTask = async (taskId: string): Promise<void> => {
    try {
      await api.deleteScheduledTask(taskId);
      setConfirmDeleteId(null);
      await onRefresh();
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    }
  };

  const copyWebhook = async (text: string): Promise<void> => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
    } catch {
      onError("Could not copy to clipboard");
    }
  };

  return (
    <div className="schedules-body" data-schedules-panel>
      <div className="schedules-toolbar">
        <span className="meta">
          {tasks.length} {tasks.length === 1 ? "schedule" : "schedules"} in this project
        </span>
        <button
          type="button"
          className="btn btn-primary"
          data-new-schedule-toggle
          onClick={() => setCreating((c) => !c)}
        >
          {creating ? "Cancel" : "+ New schedule"}
        </button>
      </div>

      {webhookBanner && (
        <div className="webhook-once-banner" data-webhook-once>
          <div className="webhook-once-head">
            <span className="pill pill-stopping">shown once</span>
            <strong>{webhookBanner.title}</strong>
          </div>
          <div className="meta">
            Copy this webhook URL into your sender now — the secret token cannot be viewed again.
          </div>
          <code className="webhook-once-url mono">{webhookBanner.url}</code>
          {webhookBanner.notice && <div className="meta">{webhookBanner.notice}</div>}
          <div className="btn-row" style={{ justifyContent: "flex-start" }}>
            <button
              type="button"
              className="btn btn-quiet"
              onClick={() => void copyWebhook(webhookBanner.url)}
            >
              {copied ? "Copied" : "Copy URL"}
            </button>
            <button
              type="button"
              className="btn btn-quiet"
              onClick={() => setWebhookBanner(null)}
            >
              Dismiss
            </button>
          </div>
        </div>
      )}

      {creating && (
        <form
          className="sched-form"
          data-schedule-form
          onSubmit={(ev) => void handleCreate(ev)}
        >
          <div className="field">
            <label className="meta">Title</label>
            <input
              type="text"
              className="input"
              data-schedule-title
              value={title}
              onChange={(ev) => setTitle(ev.target.value)}
              placeholder="e.g. Nightly dependency audit"
              required
            />
          </div>

          <div className="field">
            <label className="meta">Trigger</label>
            <select
              className="input"
              data-schedule-type
              value={schedType}
              onChange={(ev) =>
                setSchedType(ev.target.value as "interval" | "fixed_time" | "webhook")
              }
            >
              <option value="interval">Repeating interval</option>
              <option value="fixed_time">Daily / weekly time</option>
              <option value="webhook">Incoming webhook</option>
            </select>
          </div>

          {schedType === "interval" && (
            <div className="sched-inline">
              <label className="meta">Every</label>
              <input
                type="number"
                min={1}
                className="input sched-num"
                data-schedule-every
                value={everyVal}
                onChange={(ev) => setEveryVal(ev.target.value)}
              />
              <select
                className="input"
                value={everyUnit}
                onChange={(ev) =>
                  setEveryUnit(ev.target.value as "minutes" | "hours")
                }
              >
                <option value="minutes">minutes</option>
                <option value="hours">hours</option>
              </select>
            </div>
          )}

          {schedType === "fixed_time" && (
            <>
              <div className="sched-inline">
                <input
                  type="time"
                  className="input"
                  value={timeOfDay}
                  onChange={(ev) => setTimeOfDay(ev.target.value)}
                  required
                />
                <input
                  type="text"
                  className="input"
                  value={timezone}
                  onChange={(ev) => setTimezone(ev.target.value)}
                  placeholder="UTC or America/New_York"
                />
              </div>
              <div className="weekday-row">
                {WEEKDAYS.map((label, idx) => (
                  <button
                    key={label}
                    type="button"
                    className={
                      "btn-mini " + (weekdays.includes(idx) ? "btn-mini-accent" : "")
                    }
                    onClick={() => toggleWeekday(idx)}
                  >
                    {label}
                  </button>
                ))}
              </div>
              <div className="meta">Leave all days unselected to run every day.</div>
            </>
          )}

          {schedType === "webhook" && (
            <div className="meta">
              A unique webhook URL will be generated once on creation. Use{" "}
              <code>{"{{webhook.body}}"}</code> or{" "}
              <code>{"{{webhook.json.field}}"}</code> in the prompt.
            </div>
          )}

          <div className="field">
            <label className="meta">Prompt</label>
            <textarea
              className="input sched-prompt"
              data-schedule-prompt
              rows={3}
              value={prompt}
              onChange={(ev) => setPrompt(ev.target.value)}
              placeholder="What should the agent do when this triggers?"
              required
            />
          </div>

          {currentThread && (
            <label className="sched-check">
              <input
                type="checkbox"
                checked={bindCurrent}
                onChange={(ev) => setBindCurrent(ev.target.checked)}
              />
              <span>Run inside current thread ({currentThread.title})</span>
            </label>
          )}

          <div className="btn-row" style={{ justifyContent: "flex-start" }}>
            <button
              type="submit"
              className="btn btn-primary"
              data-schedule-submit
              disabled={busy || !title.trim() || !prompt.trim()}
            >
              {busy ? "Creating…" : "Create schedule"}
            </button>
          </div>
        </form>
      )}

      {tasks.length === 0 && !creating ? (
        <div className="meta sched-empty" data-schedule-empty>
          No scheduled tasks yet. Create a recurring timer or incoming webhook to automate runs for this project.
        </div>
      ) : (
        <div className="sched-list" data-schedule-list>
          {tasks.map((t) => {
            const runs = expandedRuns[t.id];
            const confirming = confirmDeleteId === t.id;
            return (
              <div
                key={t.id}
                className={"sched-card" + (!t.enabled ? " sched-paused" : "")}
                data-schedule-row={t.id}
              >
                <div className="sched-card-head">
                  <span
                    className={"dot " + (t.enabled ? "dot-good" : "dot-idle")}
                    aria-hidden
                  />
                  <span className="sched-card-title">
                    {threadDisplayTitle(t)}
                  </span>
                  <span className="chip">{formatCadence(t)}</span>
                  {!t.enabled && <span className="pill pill-muted">paused</span>}
                </div>

                <div className="sched-card-prompt" title={t.prompt}>
                  {t.prompt}
                </div>

                <div className="sched-card-meta meta">
                  {t.next_run_at && t.enabled && (
                    <span>Next: {shortTime(t.next_run_at)}</span>
                  )}
                  {t.last_run_at && (
                    <span>
                      Last: {shortTime(t.last_run_at)}
                      {t.last_run_status ? ` (${t.last_run_status})` : ""}
                    </span>
                  )}
                  {t.last_run_error && (
                    <span className="sched-err" title={t.last_run_error}>
                      Error: {t.last_run_error}
                    </span>
                  )}
                </div>

                <div className="sched-card-actions">
                  <button
                    type="button"
                    className="btn-mini"
                    data-schedule-toggle-enabled={t.id}
                    onClick={() => void toggleEnabled(t)}
                  >
                    {t.enabled ? "Pause" : "Resume"}
                  </button>
                  <button
                    type="button"
                    className="btn-mini btn-mini-accent"
                    data-schedule-run-now={t.id}
                    onClick={() => void runNow(t)}
                  >
                    Run now
                  </button>
                  <button
                    type="button"
                    className="btn-mini"
                    data-schedule-runs-toggle={t.id}
                    onClick={() => toggleRuns(t.id)}
                  >
                    Runs ({t.run_count})
                  </button>
                  {confirming ? (
                    <>
                      <button
                        type="button"
                        className="btn-mini btn-mini-crit"
                        data-schedule-delete-confirm={t.id}
                        onClick={() => void deleteTask(t.id)}
                      >
                        Confirm delete
                      </button>
                      <button
                        type="button"
                        className="btn-mini"
                        onClick={() => setConfirmDeleteId(null)}
                      >
                        Keep
                      </button>
                    </>
                  ) : (
                    <button
                      type="button"
                      className="btn-mini btn-mini-crit"
                      data-schedule-delete={t.id}
                      onClick={() => setConfirmDeleteId(t.id)}
                    >
                      Delete
                    </button>
                  )}
                </div>

                {runs !== undefined && (
                  <div className="sched-runs" data-schedule-runs={t.id}>
                    {runs === "loading" ? (
                      <div className="meta">Loading runs…</div>
                    ) : runs.length === 0 ? (
                      <div className="meta">No runs recorded yet.</div>
                    ) : (
                      runs.map((r) => (
                        <div key={r.id} className="sched-run-row">
                          <span
                            className={
                              "pill " +
                              (r.state === "failed"
                                ? "pill-crit"
                                : r.state === "dispatched"
                                  ? "pill-live"
                                  : "pill-muted")
                            }
                          >
                            {r.state}
                          </span>
                          <span className="meta">{r.trigger}</span>
                          <span className="meta">{shortTime(r.created_at)}</span>
                          {r.thread_id && (
                            <button
                              type="button"
                              className="btn-mini"
                              onClick={() => onOpenThread(r.thread_id!)}
                            >
                              Open
                            </button>
                          )}
                          {r.error && (
                            <div className="sched-err meta">{r.error}</div>
                          )}
                        </div>
                      ))
                    )}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}

export default SchedulesPanel;
