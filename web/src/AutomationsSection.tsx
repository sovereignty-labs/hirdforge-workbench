import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import {
  loopsApi,
  type AutomationActionKind,
  type AutomationRule,
  type AutomationRuleFilter,
  type AutomationRun,
  type AutomationTrigger,
  type LoopKind,
} from "./loopsApi";

const TRIGGER_OPTIONS: { value: AutomationTrigger; label: string }[] = [
  { value: "turn.ended", label: "turn.ended — Turn ended" },
  { value: "pr.check_failed", label: "pr.check_failed — PR check failed" },
  { value: "pr.checks_green", label: "pr.checks_green — PR checks green" },
  { value: "decision.held", label: "decision.held — Decision held" },
  { value: "loop.completed", label: "loop.completed — Loop completed" },
  { value: "loop.failed", label: "loop.failed — Loop failed" },
  { value: "loop.exhausted", label: "loop.exhausted — Loop exhausted" },
  { value: "session.stopped", label: "session.stopped — Session stopped" },
];

const ACTION_OPTIONS: { value: AutomationActionKind; label: string }[] = [
  { value: "enqueue_message", label: "Enqueue message" },
  { value: "start_loop", label: "Start bounded loop" },
  { value: "webhook_notify", label: "Webhook notify" },
];

function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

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

function runOutcomePillClass(outcome: string): string {
  if (outcome === "executed") return "pill pill-live";
  if (outcome === "failed") return "pill pill-crit";
  if (outcome.startsWith("skipped_")) return "pill pill-stopping";
  return "pill pill-muted";
}

function describeWebhookHost(rawUrl: string): string {
  const trimmed = rawUrl.trim();
  if (!trimmed) return "the configured URL";
  try {
    const u = new URL(trimmed);
    if (u.protocol !== "http:" && u.protocol !== "https:") return trimmed;
    return u.host || trimmed;
  } catch {
    return trimmed;
  }
}

// --- Phase 3: Event Automations Settings Section ----------------------------

export function AutomationsSection({ projectId }: { projectId?: string }) {
  const [rules, setRules] = useState<AutomationRule[] | null>(null);
  const [error, setError] = useState<string | null>(null);

  const [formOpen, setFormOpen] = useState<boolean>(false);
  const [name, setName] = useState<string>("");
  const [triggerEvent, setTriggerEvent] =
    useState<AutomationTrigger>("pr.check_failed");
  const [actionKind, setActionKind] =
    useState<AutomationActionKind>("enqueue_message");
  const [prompt, setPrompt] = useState<string>("");
  const [loopKind, setLoopKind] = useState<LoopKind>("verify-until-green");
  const [verifyCmd, setVerifyCmd] = useState<string>("");
  const [webhookUrl, setWebhookUrl] = useState<string>("");
  const [webhookAllowed, setWebhookAllowed] = useState<boolean>(false);
  const [filterState, setFilterState] = useState<string>("");
  const [cooldownSeconds, setCooldownSeconds] = useState<string>("30");
  const [submitting, setSubmitting] = useState<boolean>(false);

  const [busyRuleId, setBusyRuleId] = useState<string | null>(null);
  const [testResults, setTestResults] = useState<
    Record<
      string,
      { matched: boolean; rendered_prompt?: string; executed: boolean }
    >
  >({});
  const [runsByRule, setRunsByRule] = useState<
    Record<string, AutomationRun[] | "loading">
  >({});

  const mountedRef = useRef<boolean>(true);
  const projectIdRef = useRef<string | undefined>(projectId);
  projectIdRef.current = projectId;
  const fetchSeqRef = useRef<number>(0);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const fetchRules = useCallback(
    async (isCancelled?: () => boolean) => {
      const targetProjectId = projectId;
      if (!mountedRef.current || projectIdRef.current !== targetProjectId) {
        return;
      }
      const seq = ++fetchSeqRef.current;
      try {
        const res = await loopsApi.listAutomations(targetProjectId);
        if (
          isCancelled?.() ||
          !mountedRef.current ||
          projectIdRef.current !== targetProjectId ||
          fetchSeqRef.current !== seq
        ) {
          return;
        }
        setRules(res.rules ?? []);
        setError(null);
      } catch (err) {
        if (
          !isCancelled?.() &&
          mountedRef.current &&
          projectIdRef.current === targetProjectId &&
          fetchSeqRef.current === seq
        ) {
          setRules((prev) => prev ?? []);
          setError(errorMessage(err));
        }
      }
    },
    [projectId],
  );

  useEffect(() => {
    let cancelled = false;
    setTestResults({});
    setRunsByRule({});
    void fetchRules(() => cancelled);
    return () => {
      cancelled = true;
      fetchSeqRef.current += 1;
    };
  }, [fetchRules]);

  const handleCreate = async (ev: FormEvent): Promise<void> => {
    ev.preventDefault();
    if (submitting) return;

    if (!name.trim()) {
      setError("Rule name is required.");
      return;
    }

    let actionConfig: Record<string, unknown>;
    if (actionKind === "enqueue_message") {
      if (!prompt.trim()) {
        setError("Message prompt is required for enqueue_message.");
        return;
      }
      actionConfig = { prompt: prompt.trim() };
    } else if (actionKind === "start_loop") {
      if (loopKind === "verify-until-green" && !verifyCmd.trim()) {
        setError("Verify command is required for verify-until-green loop.");
        return;
      }
      actionConfig = {
        kind: loopKind,
        ...(verifyCmd.trim() ? { verify_command: verifyCmd.trim() } : {}),
      };
    } else {
      if (!webhookUrl.trim()) {
        setError("Webhook URL is required for webhook_notify.");
        return;
      }
      if (!webhookAllowed) {
        setError(
          "Confirm autonomous outbound webhook delivery before creating this rule.",
        );
        return;
      }
      actionConfig = { url: webhookUrl.trim() };
    }

    const parsedCooldown =
      cooldownSeconds.trim() === "" ? 30 : Number(cooldownSeconds);
    if (!Number.isFinite(parsedCooldown) || parsedCooldown < 0) {
      setError("Cooldown seconds must be a non-negative number.");
      return;
    }

    const filter: AutomationRuleFilter = filterState.trim()
      ? { state: filterState.trim() }
      : {};

    const targetProjectId = projectId;
    setSubmitting(true);
    setError(null);
    try {
      await loopsApi.createAutomation({
        ...(targetProjectId ? { project_id: targetProjectId } : {}),
        name: name.trim(),
        enabled: true,
        trigger_event: triggerEvent,
        filter,
        action_kind: actionKind,
        action_config: actionConfig,
        cooldown_seconds: Math.round(parsedCooldown),
        max_fires_per_hour: 10,
      });
      if (!mountedRef.current || projectIdRef.current !== targetProjectId) {
        return;
      }
      setName("");
      setPrompt("");
      setVerifyCmd("");
      setWebhookUrl("");
      setWebhookAllowed(false);
      setFilterState("");
      setCooldownSeconds("30");
      setFormOpen(false);
      await fetchRules();
    } catch (err) {
      if (mountedRef.current && projectIdRef.current === targetProjectId) {
        setError(errorMessage(err));
      }
    } finally {
      if (mountedRef.current) {
        setSubmitting(false);
      }
    }
  };

  const handleToggleEnabled = async (rule: AutomationRule): Promise<void> => {
    if (busyRuleId === rule.id) return;
    const targetProjectId = projectId;
    setBusyRuleId(rule.id);
    setError(null);
    try {
      const updated = await loopsApi.updateAutomation(rule.id, {
        enabled: !rule.enabled,
      });
      if (!mountedRef.current || projectIdRef.current !== targetProjectId) {
        return;
      }
      setRules((prev) =>
        (prev ?? []).map((r) => (r.id === rule.id ? updated : r)),
      );
    } catch (err) {
      if (mountedRef.current && projectIdRef.current === targetProjectId) {
        setError(errorMessage(err));
      }
    } finally {
      if (mountedRef.current) {
        setBusyRuleId((prev) => (prev === rule.id ? null : prev));
      }
    }
  };

  const handleTest = async (rule: AutomationRule): Promise<void> => {
    if (busyRuleId === rule.id) return;
    const targetProjectId = projectId;
    setBusyRuleId(rule.id);
    setError(null);
    try {
      const res = await loopsApi.testAutomation(rule.id, {
        ...(targetProjectId ? { project_id: targetProjectId } : {}),
        execute: false,
      });
      if (!mountedRef.current || projectIdRef.current !== targetProjectId) {
        return;
      }
      setTestResults((prev) => ({
        ...prev,
        [rule.id]: {
          matched: res.matched,
          rendered_prompt: res.rendered_prompt,
          executed: res.executed,
        },
      }));
    } catch (err) {
      if (mountedRef.current && projectIdRef.current === targetProjectId) {
        setError(errorMessage(err));
      }
    } finally {
      if (mountedRef.current) {
        setBusyRuleId((prev) => (prev === rule.id ? null : prev));
      }
    }
  };

  const handleToggleRuns = async (ruleId: string): Promise<void> => {
    if (runsByRule[ruleId] !== undefined) {
      setRunsByRule((prev) => {
        const next = { ...prev };
        delete next[ruleId];
        return next;
      });
      return;
    }
    const targetProjectId = projectId;
    setRunsByRule((prev) => ({ ...prev, [ruleId]: "loading" }));
    setError(null);
    try {
      const res = await loopsApi.listAutomationRuns(ruleId);
      if (!mountedRef.current || projectIdRef.current !== targetProjectId) {
        return;
      }
      setRunsByRule((prev) => ({ ...prev, [ruleId]: res.runs ?? [] }));
    } catch (err) {
      if (mountedRef.current && projectIdRef.current === targetProjectId) {
        setRunsByRule((prev) => {
          const next = { ...prev };
          delete next[ruleId];
          return next;
        });
        setError(errorMessage(err));
      }
    }
  };

  const handleDelete = async (ruleId: string): Promise<void> => {
    if (busyRuleId === ruleId) return;
    const targetProjectId = projectId;
    setBusyRuleId(ruleId);
    setError(null);
    try {
      await loopsApi.deleteAutomation(ruleId);
      if (!mountedRef.current || projectIdRef.current !== targetProjectId) {
        return;
      }
      setRules((prev) => (prev ?? []).filter((r) => r.id !== ruleId));
    } catch (err) {
      if (mountedRef.current && projectIdRef.current === targetProjectId) {
        setError(errorMessage(err));
      }
    } finally {
      if (mountedRef.current) {
        setBusyRuleId((prev) => (prev === ruleId ? null : prev));
      }
    }
  };

  return (
    <div className="card" data-automations-section>
      <div className="view-sub">
        <div className="label">Event Automations</div>
        <button
          type="button"
          className="btn btn-primary"
          style={{ marginLeft: "auto" }}
          data-automation-new-toggle
          aria-expanded={formOpen}
          onClick={() => setFormOpen((o) => !o)}
        >
          {formOpen ? "Cancel" : "+ New rule"}
        </button>
      </div>

      <div className="section-desc">
        Trigger queued messages, bounded loops, or webhooks automatically on
        Workbench lifecycle events — guarded by cooldowns, hourly caps, and
        recursion protection.
      </div>

      {error && (
        <div className="banner" data-automation-error role="alert">
          <span className="banner-text">{error}</span>
          <button
            type="button"
            className="banner-x"
            onClick={() => setError(null)}
            aria-label="Dismiss automation error"
          >
            ×
          </button>
        </div>
      )}

      {formOpen && (
        <form
          className="form"
          data-automation-form
          onSubmit={(ev) => void handleCreate(ev)}
          style={{
            padding: "12px",
            border: "1px solid var(--line)",
            borderRadius: "var(--r-md)",
            background: "var(--ground)",
          }}
        >
          <div className="field">
            <label className="meta" htmlFor="automation-name">
              Rule name
            </label>
            <input
              id="automation-name"
              type="text"
              className="input"
              data-automation-name
              value={name}
              onChange={(ev) => setName(ev.target.value)}
              placeholder="e.g. Auto-investigate failed PR checks"
              disabled={submitting}
            />
          </div>

          <div className="field">
            <label className="meta" htmlFor="automation-trigger">
              Trigger event
            </label>
            <select
              id="automation-trigger"
              className="input"
              data-automation-trigger
              value={triggerEvent}
              onChange={(ev) =>
                setTriggerEvent(ev.target.value as AutomationTrigger)
              }
              disabled={submitting}
            >
              {TRIGGER_OPTIONS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </div>

          <div className="field">
            <label className="meta" htmlFor="automation-action">
              Action kind
            </label>
            <select
              id="automation-action"
              className="input"
              data-automation-action
              value={actionKind}
              onChange={(ev) => {
                setActionKind(ev.target.value as AutomationActionKind);
                setWebhookAllowed(false);
              }}
              disabled={submitting}
            >
              {ACTION_OPTIONS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </div>

          {actionKind === "enqueue_message" && (
            <div className="field">
              <label className="meta" htmlFor="automation-prompt">
                Message prompt (supports {"{{thread_id}}"}, {"{{error}}"},{" "}
                {"{{branch}}"})
              </label>
              <textarea
                id="automation-prompt"
                className="input"
                data-automation-prompt
                rows={3}
                value={prompt}
                onChange={(ev) => setPrompt(ev.target.value)}
                placeholder="Investigate {{error}} on branch {{branch}} for thread {{thread_id}}"
                disabled={submitting}
              />
            </div>
          )}

          {actionKind === "start_loop" && (
            <>
              <div className="field">
                <label className="meta" htmlFor="automation-loop-kind">
                  Loop kind
                </label>
                <select
                  id="automation-loop-kind"
                  className="input"
                  data-automation-loop-kind
                  value={loopKind}
                  onChange={(ev) => setLoopKind(ev.target.value as LoopKind)}
                  disabled={submitting}
                >
                  <option value="verify-until-green">verify-until-green</option>
                  <option value="implement-review-fix">
                    implement-review-fix
                  </option>
                  <option value="queue-drain">queue-drain</option>
                </select>
              </div>
              <div className="field">
                <label className="meta" htmlFor="automation-verify-cmd">
                  Verify command
                </label>
                <input
                  id="automation-verify-cmd"
                  type="text"
                  className="input mono"
                  data-automation-verify-cmd
                  value={verifyCmd}
                  onChange={(ev) => setVerifyCmd(ev.target.value)}
                  placeholder="go test ./..."
                  disabled={submitting}
                />
              </div>
            </>
          )}

          {actionKind === "webhook_notify" && (
            <>
              <div className="field">
                <label className="meta" htmlFor="automation-webhook-url">
                  Webhook URL
                </label>
                <input
                  id="automation-webhook-url"
                  type="url"
                  className="input mono"
                  data-automation-webhook-url
                  value={webhookUrl}
                  onChange={(ev) => {
                    setWebhookUrl(ev.target.value);
                    setWebhookAllowed(false);
                  }}
                  placeholder="https://example.internal/hooks/workbench"
                  disabled={submitting}
                />
              </div>
              <div
                data-automation-webhook-disclosure
                style={{
                  display: "flex",
                  flexDirection: "column",
                  gap: "6px",
                  padding: "10px 12px",
                  border: "1px solid var(--warn)",
                  borderRadius: "var(--r-md)",
                  background: "var(--surface)",
                  fontSize: "12px",
                  color: "var(--text-2)",
                }}
              >
                <div style={{ fontWeight: 600, color: "var(--text)" }}>
                  What you are allowing (autonomous outbound webhook)
                </div>
                <div>
                  Workbench will send autonomous HTTP{" "}
                  <span className="mono">POST</span> requests to{" "}
                  <span className="mono" style={{ color: "var(--text)" }}>
                    {describeWebhookHost(webhookUrl)}
                  </span>{" "}
                  whenever <span className="mono">{triggerEvent}</span> matches,
                  with no per-fire approval prompt (HTTP redirects disabled,{" "}
                  <span className="mono">http/https</span> only, bounded by
                  cooldown &amp; hourly caps).
                </div>
                <div>
                  Payload contains JSON <span className="mono">event</span>{" "}
                  metadata (<span className="mono">kind</span>,{" "}
                  <span className="mono">project_id</span>,{" "}
                  <span className="mono">thread_id</span>, and event payload
                  fields) plus <span className="mono">rule</span> (
                  <span className="mono">id</span>,{" "}
                  <span className="mono">name</span>,{" "}
                  <span className="mono">trigger_event</span>). No Workbench
                  secrets or auth tokens are included.
                </div>
                <label
                  style={{
                    display: "flex",
                    alignItems: "flex-start",
                    gap: "8px",
                    marginTop: "2px",
                    cursor: "pointer",
                    color: "var(--text)",
                    fontWeight: 500,
                  }}
                >
                  <input
                    type="checkbox"
                    data-automation-webhook-allow
                    checked={webhookAllowed}
                    onChange={(ev) => setWebhookAllowed(ev.target.checked)}
                    disabled={submitting}
                    style={{ marginTop: "2px" }}
                  />
                  <span>
                    Allow autonomous outbound POSTs to{" "}
                    <span className="mono">
                      {describeWebhookHost(webhookUrl)}
                    </span>{" "}
                    on <span className="mono">{triggerEvent}</span>
                  </span>
                </label>
              </div>
            </>
          )}

          <div className="field">
            <label className="meta" htmlFor="automation-filter-state">
              Filter state (optional)
            </label>
            <input
              id="automation-filter-state"
              type="text"
              className="input"
              data-automation-filter-state
              value={filterState}
              onChange={(ev) => setFilterState(ev.target.value)}
              placeholder="e.g. error"
              disabled={submitting}
            />
          </div>

          <div className="field">
            <label className="meta" htmlFor="automation-cooldown">
              Cooldown (seconds)
            </label>
            <input
              id="automation-cooldown"
              type="number"
              min={5}
              max={86400}
              className="input mono"
              data-automation-cooldown
              value={cooldownSeconds}
              onChange={(ev) => setCooldownSeconds(ev.target.value)}
              disabled={submitting}
            />
          </div>

          <div className="btn-row" style={{ justifyContent: "flex-start" }}>
            <button
              type="submit"
              className="btn btn-primary"
              data-automation-submit
              disabled={submitting}
            >
              {submitting ? "Creating…" : "Create rule"}
            </button>
            <button
              type="button"
              className="btn btn-ghost"
              disabled={submitting}
              onClick={() => setFormOpen(false)}
            >
              Cancel
            </button>
          </div>
        </form>
      )}

      <div
        data-automation-list
        style={{ display: "flex", flexDirection: "column", gap: "8px" }}
      >
        {rules === null && <div className="meta">Loading…</div>}
        {rules !== null && rules.length === 0 && (
          <div className="meta">
            No automation rules configured yet. Create a rule to react to
            Workbench lifecycle events automatically.
          </div>
        )}
        {rules?.map((rule) => {
          const testResult = testResults[rule.id];
          const runs = runsByRule[rule.id];
          const isBusy = busyRuleId === rule.id;
          return (
            <div
              key={rule.id}
              data-automation-row={rule.id}
              style={{
                display: "flex",
                flexDirection: "column",
                gap: "8px",
                padding: "10px 12px",
                border: "1px solid var(--line-soft)",
                borderRadius: "var(--r-md)",
                background: "var(--ground)",
                opacity: rule.enabled ? 1 : 0.78,
              }}
            >
              <div
                style={{
                  display: "flex",
                  alignItems: "center",
                  gap: "8px",
                  flexWrap: "wrap",
                }}
              >
                <span
                  className={"dot " + (rule.enabled ? "dot-good" : "dot-idle")}
                  aria-hidden
                />
                <span style={{ fontWeight: 600, color: "var(--text)" }}>
                  {rule.name}
                </span>
                <span className="chip">{rule.trigger_event}</span>
                <span className="chip">{rule.action_kind}</span>
                <span className="chip mono">{rule.cooldown_seconds}s cd</span>
                <span className="chip mono">{rule.max_fires_per_hour}/hr</span>
                {rule.filter?.state && (
                  <span className="chip">state={rule.filter.state}</span>
                )}
              </div>

              {rule.action_kind === "webhook_notify" &&
                typeof rule.action_config?.url === "string" &&
                rule.action_config.url.trim() !== "" && (
                  <div
                    className="meta mono"
                    data-automation-webhook-summary={rule.id}
                    style={{ whiteSpace: "normal", overflowWrap: "anywhere" }}
                  >
                    POST {rule.action_config.url} · autonomous outbound ·
                    redirects blocked
                  </div>
                )}

              {testResult && (
                <div
                  style={{
                    display: "flex",
                    alignItems: "center",
                    gap: "8px",
                    flexWrap: "wrap",
                  }}
                >
                  <span
                    className={
                      "pill " + (testResult.matched ? "pill-live" : "pill-muted")
                    }
                  >
                    {testResult.matched ? "dry-run: matched" : "dry-run: no match"}
                  </span>
                  {testResult.rendered_prompt && (
                    <span
                      className="meta mono"
                      style={{ whiteSpace: "normal" }}
                    >
                      {testResult.rendered_prompt}
                    </span>
                  )}
                </div>
              )}

              <div
                style={{
                  display: "flex",
                  alignItems: "center",
                  gap: "6px",
                  flexWrap: "wrap",
                }}
              >
                <button
                  type="button"
                  role="switch"
                  aria-checked={rule.enabled}
                  className={
                    "btn " + (rule.enabled ? "btn-ghost" : "btn-quiet")
                  }
                  data-automation-toggle={rule.id}
                  disabled={isBusy}
                  onClick={() => void handleToggleEnabled(rule)}
                  style={{ padding: "4px 9px", fontSize: "12px" }}
                >
                  {rule.enabled ? "Enabled" : "Disabled"}
                </button>
                <button
                  type="button"
                  className="btn btn-ghost"
                  data-automation-test={rule.id}
                  disabled={isBusy}
                  onClick={() => void handleTest(rule)}
                >
                  Test
                </button>
                <button
                  type="button"
                  className="btn btn-ghost"
                  data-automation-runs-toggle={rule.id}
                  aria-expanded={runs !== undefined}
                  onClick={() => void handleToggleRuns(rule.id)}
                >
                  Runs
                </button>
                <button
                  type="button"
                  className="btn btn-stop"
                  data-automation-delete={rule.id}
                  disabled={isBusy}
                  onClick={() => void handleDelete(rule.id)}
                  style={{
                    marginLeft: "auto",
                    padding: "4px 10px",
                    fontSize: "12px",
                  }}
                >
                  Delete
                </button>
              </div>

              {runs !== undefined && (
                <div
                  style={{
                    display: "flex",
                    flexDirection: "column",
                    gap: "6px",
                    paddingTop: "8px",
                    borderTop: "1px solid var(--line-soft)",
                  }}
                >
                  {runs === "loading" ? (
                    <div className="meta">Loading runs…</div>
                  ) : runs.length === 0 ? (
                    <div className="meta">No automation runs recorded yet.</div>
                  ) : (
                    runs.map((run) => (
                      <div
                        key={run.id}
                        style={{
                          display: "flex",
                          alignItems: "center",
                          gap: "8px",
                          flexWrap: "wrap",
                          fontSize: "11.5px",
                        }}
                      >
                        <span className={runOutcomePillClass(run.outcome)}>
                          {run.outcome}
                        </span>
                        <span className="chip">{run.event_kind}</span>
                        <span className="meta mono">{run.duration_ms}ms</span>
                        <span className="meta">{shortTime(run.created_at)}</span>
                        {run.error && (
                          <span
                            className="meta mono"
                            style={{
                              color: "var(--crit)",
                              whiteSpace: "normal",
                            }}
                          >
                            {run.error}
                          </span>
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
    </div>
  );
}

export default AutomationsSection;
