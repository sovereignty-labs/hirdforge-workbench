import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { isAbortError, type PackLoopPresetRef } from "./api";
import {
  loopsApi,
  type LoopIteration,
  type LoopKind,
  type LoopRun,
  type LoopStatus,
} from "./loopsApi";
import { loopsCache } from "./threadCache";

interface CachedLoopsEntry {
  loops: LoopRun[];
  activeLoopId: string;
}

const LOOP_DEFAULT_ITERS: Record<LoopKind, number> = {
  "verify-until-green": 3,
  "implement-review-fix": 2,
  "queue-drain": 10,
};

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

function loopStatusPillClass(status: LoopStatus): string {
  switch (status) {
    case "running":
    case "completed":
      return "pill pill-live";
    case "pending":
      return "pill pill-stopping";
    case "failed":
    case "exhausted":
      return "pill pill-crit";
    case "cancelled":
    default:
      return "pill pill-muted";
  }
}

function loopStatusDotClass(status: LoopStatus): string {
  switch (status) {
    case "running":
      return "dot dot-live";
    case "completed":
      return "dot dot-good";
    case "pending":
      return "dot dot-wait";
    case "failed":
    case "exhausted":
      return "dot dot-crit";
    case "cancelled":
    default:
      return "dot dot-stopped";
  }
}

function isLoopActive(status: LoopStatus): boolean {
  return status === "running" || status === "pending";
}

function formatReviewerLabel(
  loop: Pick<LoopRun, "review_harness" | "review_model">,
): string | null {
  const harness = loop.review_harness?.trim();
  const model = loop.review_model?.trim();
  if (harness && model) return `${harness}/${model}`;
  if (model) return model;
  if (harness) return harness;
  return null;
}

// --- Phase 3: Thread Bounded Loops Bar --------------------------------------

export interface ThreadLoopSummary {
  active: boolean;
  activeStatus: LoopStatus | null;
  activeIteration: number;
  activeMaxIterations: number;
  total: number;
}

export function ThreadLoopsBar({
  threadId,
  refreshTick = 0,
  packLoopPresets = [],
  open = true,
  onSummaryChange,
}: {
  threadId: string;
  refreshTick?: number;
  packLoopPresets?: PackLoopPresetRef[];
  open?: boolean;
  onSummaryChange?: (summary: ThreadLoopSummary) => void;
}) {
  const [loops, setLoops] = useState<LoopRun[]>(
    () => (loopsCache.get(threadId) as CachedLoopsEntry | undefined)?.loops ?? [],
  );
  const [activeLoopId, setActiveLoopId] = useState<string>(
    () =>
      (loopsCache.get(threadId) as CachedLoopsEntry | undefined)?.activeLoopId ??
      "",
  );
  const [loading, setLoading] = useState<boolean>(false);
  const [error, setError] = useState<string | null>(null);

  const [startOpen, setStartOpen] = useState<boolean>(false);
  const [historyOpen, setHistoryOpen] = useState<boolean>(false);
  const [selectedPresetKey, setSelectedPresetKey] = useState<string>("");
  const [kind, setKind] = useState<LoopKind>("verify-until-green");
  const [goal, setGoal] = useState<string>("");
  const [verifyCommand, setVerifyCommand] = useState<string>("");
  const [reviewPrompt, setReviewPrompt] = useState<string>("");
  const [reviewHarness, setReviewHarness] = useState<string>("");
  const [reviewModel, setReviewModel] = useState<string>("");
  const [maxIterations, setMaxIterations] = useState<string>(
    String(LOOP_DEFAULT_ITERS["verify-until-green"]),
  );
  const [maxWallClockSec, setMaxWallClockSec] = useState<string>("");
  const [submitting, setSubmitting] = useState<boolean>(false);
  const [cancellingId, setCancellingId] = useState<string | null>(null);

  const [expandedLoopId, setExpandedLoopId] = useState<string | null>(null);
  const [iterationsByLoop, setIterationsByLoop] = useState<
    Record<string, LoopIteration[] | "loading">
  >({});

  const threadIdRef = useRef(threadId);
  threadIdRef.current = threadId;
  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const fetchLoops = useCallback(
    async (isCancelled?: () => boolean, signal?: AbortSignal) => {
      const targetThreadId = threadId;
      setLoading(true);
      try {
        const res = await loopsApi.listThreadLoops(
          targetThreadId,
          false,
          signal ? { signal } : undefined,
        );
        if (
          isCancelled?.() ||
          signal?.aborted ||
          !mountedRef.current ||
          threadIdRef.current !== targetThreadId
        ) {
          return;
        }
        const nextLoops = res.loops ?? [];
        const nextActiveId = res.active_loop_id ?? "";
        loopsCache.set(targetThreadId, {
          loops: nextLoops,
          activeLoopId: nextActiveId,
        } satisfies CachedLoopsEntry);
        setLoops(nextLoops);
        setActiveLoopId(nextActiveId);
        setError(null);
      } catch (err) {
        if (
          !isAbortError(err) &&
          !isCancelled?.() &&
          !signal?.aborted &&
          mountedRef.current &&
          threadIdRef.current === targetThreadId
        ) {
          setError(errorMessage(err));
        }
      } finally {
        if (
          !isCancelled?.() &&
          !signal?.aborted &&
          mountedRef.current &&
          threadIdRef.current === targetThreadId
        ) {
          setLoading(false);
        }
      }
    },
    [threadId],
  );

  useEffect(() => {
    const cached = loopsCache.get(threadId) as CachedLoopsEntry | undefined;
    setLoops(cached?.loops ?? []);
    setActiveLoopId(cached?.activeLoopId ?? "");
    setError(null);
    setStartOpen(false);
    setHistoryOpen(false);
    setExpandedLoopId(null);
    setIterationsByLoop({});
    setSelectedPresetKey("");
    setMaxWallClockSec("");
  }, [threadId]);

  useEffect(() => {
    const ac = new AbortController();
    void fetchLoops(() => ac.signal.aborted, ac.signal);
    return () => {
      ac.abort();
    };
  }, [fetchLoops, refreshTick]);

  useEffect(() => {
    if (!open) return;
    const ac = new AbortController();
    void fetchLoops(() => ac.signal.aborted, ac.signal);
    return () => {
      ac.abort();
    };
  }, [open, fetchLoops]);

  const active =
    loops.find((l) => l.id === activeLoopId && isLoopActive(l.status)) ??
    loops.find((l) => isLoopActive(l.status)) ??
    null;
  const latest = active ?? loops[0] ?? null;
  const latestReviewer = latest ? formatReviewerLabel(latest) : null;

  useEffect(() => {
    if (!active) return;
    let cancelled = false;
    const timer = window.setInterval(() => {
      void loopsApi
        .listThreadLoops(threadId, historyOpen)
        .then((res) => {
          if (cancelled) return;
          const nextLoops = res.loops ?? [];
          const nextActiveId = res.active_loop_id ?? "";
          loopsCache.set(threadId, {
            loops: nextLoops,
            activeLoopId: nextActiveId,
          } satisfies CachedLoopsEntry);
          setLoops(nextLoops);
          setActiveLoopId(nextActiveId);
        })
        .catch(() => {});
    }, 2500);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [active?.id, active?.status, threadId, historyOpen]);

  useEffect(() => {
    onSummaryChange?.({
      active: active !== null,
      activeStatus: active?.status ?? null,
      activeIteration: active?.current_iteration ?? 0,
      activeMaxIterations: active?.max_iterations ?? 0,
      total: loops.length,
    });
  }, [
    active?.id,
    active?.status,
    active?.current_iteration,
    active?.max_iterations,
    loops.length,
    onSummaryChange,
  ]);

  const handleKindChange = (nextKind: LoopKind): void => {
    const prevDefault = String(LOOP_DEFAULT_ITERS[kind]);
    setKind(nextKind);
    if (maxIterations.trim() === "" || maxIterations.trim() === prevDefault) {
      setMaxIterations(String(LOOP_DEFAULT_ITERS[nextKind]));
    }
  };

  const handlePresetSelect = (val: string): void => {
    setSelectedPresetKey(val);
    if (!val) return;
    const preset = packLoopPresets.find((p) => `${p.pack_id}:${p.id}` === val);
    if (!preset) return;
    const nextKind: LoopKind =
      preset.kind === "implement-review-fix"
        ? "implement-review-fix"
        : preset.kind === "queue-drain"
          ? "queue-drain"
          : "verify-until-green";
    setKind(nextKind);
    setMaxIterations(
      preset.max_iterations && preset.max_iterations > 0
        ? String(preset.max_iterations)
        : String(LOOP_DEFAULT_ITERS[nextKind]),
    );
    setMaxWallClockSec(
      preset.timeout_seconds && preset.timeout_seconds > 0
        ? String(preset.timeout_seconds)
        : "",
    );
    setVerifyCommand(preset.verify_command ?? "");
    setReviewPrompt(preset.review_prompt ?? "");
    setReviewHarness(preset.review_harness ?? "");
    setReviewModel(preset.review_model ?? "");
  };

  const handleCancelStartForm = (): void => {
    setSelectedPresetKey("");
    setMaxWallClockSec("");
    setReviewHarness("");
    setReviewModel("");
    setStartOpen(false);
  };

  const handleStart = async (ev: FormEvent): Promise<void> => {
    ev.preventDefault();
    if (submitting) return;
    if (kind === "verify-until-green" && verifyCommand.trim() === "") {
      setError("Verify command is required for verify-until-green loops.");
      return;
    }
    const parsedIter = Number(maxIterations);
    if (
      maxIterations.trim() !== "" &&
      (!Number.isInteger(parsedIter) || parsedIter < 1)
    ) {
      setError("Max iterations must be a positive integer.");
      return;
    }
    const trimmedWallClock = maxWallClockSec.trim();
    const parsedWallClock = Number(trimmedWallClock);
    if (
      trimmedWallClock !== "" &&
      (!Number.isInteger(parsedWallClock) || parsedWallClock < 1)
    ) {
      setError("Max wall-clock (sec) must be a positive integer.");
      return;
    }

    const targetThreadId = threadId;
    setSubmitting(true);
    setError(null);
    try {
      await loopsApi.startThreadLoop(targetThreadId, {
        kind,
        ...(goal.trim() ? { goal: goal.trim() } : {}),
        ...(kind === "verify-until-green" && verifyCommand.trim()
          ? { verify_command: verifyCommand.trim() }
          : {}),
        ...(kind === "implement-review-fix" && reviewPrompt.trim()
          ? { review_prompt: reviewPrompt.trim() }
          : {}),
        ...(kind === "implement-review-fix" && reviewHarness.trim()
          ? { review_harness: reviewHarness.trim() }
          : {}),
        ...(kind === "implement-review-fix" && reviewModel.trim()
          ? { review_model: reviewModel.trim() }
          : {}),
        ...(maxIterations.trim() ? { max_iterations: parsedIter } : {}),
        ...(trimmedWallClock !== ""
          ? { max_wall_clock_sec: parsedWallClock }
          : {}),
      });
      if (!mountedRef.current || threadIdRef.current !== targetThreadId) {
        return;
      }
      setSelectedPresetKey("");
      setGoal("");
      setVerifyCommand("");
      setReviewPrompt("");
      setReviewHarness("");
      setReviewModel("");
      setMaxWallClockSec("");
      setStartOpen(false);
      await fetchLoops();
    } catch (err) {
      if (mountedRef.current && threadIdRef.current === targetThreadId) {
        setError(errorMessage(err));
      }
    } finally {
      if (mountedRef.current) {
        setSubmitting(false);
      }
    }
  };

  const handleCancel = async (loopId: string): Promise<void> => {
    if (cancellingId === loopId) return;
    const targetThreadId = threadId;
    setCancellingId(loopId);
    setError(null);
    try {
      await loopsApi.cancelLoopRun(loopId);
      if (!mountedRef.current || threadIdRef.current !== targetThreadId) {
        return;
      }
      await fetchLoops();
    } catch (err) {
      if (mountedRef.current && threadIdRef.current === targetThreadId) {
        setError(errorMessage(err));
      }
    } finally {
      if (mountedRef.current) {
        setCancellingId(null);
      }
    }
  };

  const toggleLoopIterations = async (loopId: string): Promise<void> => {
    if (expandedLoopId === loopId) {
      setExpandedLoopId(null);
      return;
    }
    const targetThreadId = threadId;
    setExpandedLoopId(loopId);
    setIterationsByLoop((prev) => ({ ...prev, [loopId]: "loading" }));
    try {
      const res = await loopsApi.getLoopRun(loopId);
      if (!mountedRef.current || threadIdRef.current !== targetThreadId) {
        return;
      }
      setIterationsByLoop((prev) => ({
        ...prev,
        [loopId]: res.iterations ?? res.loop.iterations ?? [],
      }));
    } catch (err) {
      if (!mountedRef.current || threadIdRef.current !== targetThreadId) {
        return;
      }
      setIterationsByLoop((prev) => {
        const next = { ...prev };
        delete next[loopId];
        return next;
      });
      setError(errorMessage(err));
    }
  };

  if (!open) {
    return null;
  }

  return (
    <div className="op-bar op-strip-loops" data-loops-bar>
      <div className="loops-bar-head">
        <span className="label">Bounded loops</span>

        {latest ? (
          <>
            <span className={loopStatusDotClass(latest.status)} aria-hidden />
            <span
              className={loopStatusPillClass(latest.status)}
              data-loop-status={latest.status}
              title={latest.reason || undefined}
            >
              {latest.status}
            </span>
            <span className="chip mono" title="Iterations used / maximum">
              {latest.current_iteration}/{latest.max_iterations}
            </span>
            <span className="chip">{latest.kind}</span>
            {latestReviewer && (
              <span
                className="chip mono"
                data-loop-reviewer-badge
                title="Cross-model reviewer"
                style={{ border: "1px solid var(--line)" }}
              >
                review: {latestReviewer}
              </span>
            )}
            {latest.goal && (
              <span
                className="meta"
                title={latest.goal}
                style={{ maxWidth: "24rem" }}
              >
                {latest.goal}
              </span>
            )}
          </>
        ) : (
          <span className="meta">{loading ? "Loading…" : "No active loop"}</span>
        )}

        <div className="loops-bar-actions">
          {active && (
            <button
              type="button"
              className="btn btn-stop"
              data-loop-cancel={active.id}
              disabled={cancellingId === active.id}
              onClick={() => void handleCancel(active.id)}
            >
              {cancellingId === active.id ? "Cancelling…" : "Cancel"}
            </button>
          )}
          <button
            type="button"
            className="btn btn-ghost"
            data-loop-history-toggle
            aria-expanded={historyOpen}
            onClick={() => setHistoryOpen((o) => !o)}
          >
            {historyOpen ? "Hide history" : `History (${loops.length})`}
          </button>
          <button
            type="button"
            className="btn btn-primary"
            data-loop-start-toggle
            aria-expanded={startOpen}
            onClick={() => {
              if (startOpen) {
                handleCancelStartForm();
              } else {
                setStartOpen(true);
              }
            }}
          >
            {startOpen ? "Close" : "+ Start loop"}
          </button>
        </div>
      </div>

      {error && (
        <div className="banner" data-loop-error role="alert">
          <span className="banner-text">{error}</span>
          <button
            type="button"
            className="banner-x"
            onClick={() => setError(null)}
            aria-label="Dismiss loop error"
          >
            ×
          </button>
        </div>
      )}

      {startOpen && (
        <form
          className="form"
          data-loop-start-form
          onSubmit={(ev) => void handleStart(ev)}
          style={{
            padding: "10px 12px",
            border: "1px solid var(--line)",
            borderRadius: "var(--r-md)",
            background: "var(--ground)",
          }}
        >
          {packLoopPresets.length > 0 && (
            <div className="field">
              <label className="meta" htmlFor={`loop-preset-${threadId}`}>
                Load pack preset
              </label>
              <select
                id={`loop-preset-${threadId}`}
                className="input"
                data-loop-preset-select
                aria-label="Load pack loop preset"
                value={selectedPresetKey}
                onChange={(ev) => handlePresetSelect(ev.target.value)}
                disabled={submitting}
              >
                <option value="">Custom loop (manual)</option>
                {packLoopPresets.map((p) => {
                  const key = `${p.pack_id}:${p.id}`;
                  return (
                    <option key={key} value={key}>
                      {p.name} ({p.pack_id})
                    </option>
                  );
                })}
              </select>
            </div>
          )}

          <div
            style={{
              display: "grid",
              gridTemplateColumns: "repeat(auto-fit, minmax(180px, 1fr))",
              gap: "8px 10px",
            }}
          >
            <div className="field">
              <label className="meta" htmlFor={`loop-kind-${threadId}`}>
                Loop kind
              </label>
              <select
                id={`loop-kind-${threadId}`}
                className="input"
                data-loop-kind
                value={kind}
                onChange={(ev) => handleKindChange(ev.target.value as LoopKind)}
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
              <label className="meta" htmlFor={`loop-max-iter-${threadId}`}>
                Max iterations
              </label>
              <input
                id={`loop-max-iter-${threadId}`}
                type="number"
                min={1}
                max={20}
                className="input mono"
                data-loop-max-iter
                value={maxIterations}
                onChange={(ev) => setMaxIterations(ev.target.value)}
                disabled={submitting}
              />
            </div>

            <div className="field">
              <label
                className="meta"
                htmlFor={`loop-max-wall-clock-${threadId}`}
              >
                Max wall-clock (sec)
              </label>
              <input
                id={`loop-max-wall-clock-${threadId}`}
                type="number"
                min={1}
                className="input mono"
                data-loop-max-wall-clock
                value={maxWallClockSec}
                onChange={(ev) => setMaxWallClockSec(ev.target.value)}
                placeholder="Optional"
                disabled={submitting}
              />
            </div>
          </div>

          <div className="field">
            <label className="meta" htmlFor={`loop-goal-${threadId}`}>
              Goal
            </label>
            <input
              id={`loop-goal-${threadId}`}
              type="text"
              className="input"
              data-loop-goal
              value={goal}
              onChange={(ev) => setGoal(ev.target.value)}
              placeholder="Describe what this loop should achieve…"
              disabled={submitting}
            />
          </div>

          {kind === "verify-until-green" && (
            <div className="field">
              <label className="meta" htmlFor={`loop-verify-cmd-${threadId}`}>
                Verify command
              </label>
              <input
                id={`loop-verify-cmd-${threadId}`}
                type="text"
                className="input mono"
                data-loop-verify-cmd
                value={verifyCommand}
                onChange={(ev) => setVerifyCommand(ev.target.value)}
                placeholder="go test ./..."
                disabled={submitting}
              />
            </div>
          )}

          {kind === "implement-review-fix" && (
            <>
              <div className="field">
                <label
                  className="meta"
                  htmlFor={`loop-review-prompt-${threadId}`}
                >
                  Review prompt
                </label>
                <input
                  id={`loop-review-prompt-${threadId}`}
                  type="text"
                  className="input"
                  data-loop-review-prompt
                  value={reviewPrompt}
                  onChange={(ev) => setReviewPrompt(ev.target.value)}
                  placeholder="Optional instructions for the review pass…"
                  disabled={submitting}
                />
              </div>

              <div
                style={{
                  display: "grid",
                  gridTemplateColumns: "repeat(auto-fit, minmax(180px, 1fr))",
                  gap: "8px 10px",
                }}
              >
                <div className="field">
                  <label
                    className="meta"
                    htmlFor={`loop-review-harness-${threadId}`}
                  >
                    Review harness (optional)
                  </label>
                  <input
                    id={`loop-review-harness-${threadId}`}
                    type="text"
                    className="input mono"
                    data-loop-review-harness
                    value={reviewHarness}
                    onChange={(ev) => setReviewHarness(ev.target.value)}
                    placeholder="e.g. claude-code"
                    disabled={submitting}
                  />
                </div>

                <div className="field">
                  <label
                    className="meta"
                    htmlFor={`loop-review-model-${threadId}`}
                  >
                    Review model (optional)
                  </label>
                  <input
                    id={`loop-review-model-${threadId}`}
                    type="text"
                    className="input mono"
                    data-loop-review-model
                    value={reviewModel}
                    onChange={(ev) => setReviewModel(ev.target.value)}
                    placeholder="e.g. claude-opus-5-5"
                    disabled={submitting}
                  />
                </div>
              </div>
            </>
          )}

          <div className="btn-row" style={{ justifyContent: "flex-start" }}>
            <button
              type="submit"
              className="btn btn-primary"
              data-loop-start-submit
              disabled={submitting}
            >
              {submitting ? "Starting…" : "Start loop"}
            </button>
            <button
              type="button"
              className="btn btn-ghost"
              disabled={submitting}
              onClick={handleCancelStartForm}
            >
              Cancel
            </button>
          </div>
        </form>
      )}

      {historyOpen && (
        <div style={{ display: "flex", flexDirection: "column", gap: "6px" }}>
          {loops.length === 0 ? (
            <div className="meta">No bounded loops recorded on this thread yet.</div>
          ) : (
            loops.map((loop) => {
              const isExpanded = expandedLoopId === loop.id;
              const iterState = iterationsByLoop[loop.id] ?? loop.iterations;
              const rowReviewer = formatReviewerLabel(loop);
              return (
                <div
                  key={loop.id}
                  data-loop-row={loop.id}
                  style={{
                    display: "flex",
                    flexDirection: "column",
                    gap: "6px",
                    padding: "8px 10px",
                    border: "1px solid var(--line-soft)",
                    borderRadius: "var(--r-md)",
                    background: "var(--ground)",
                  }}
                >
                  <button
                    type="button"
                    onClick={() => void toggleLoopIterations(loop.id)}
                    aria-expanded={isExpanded}
                    style={{
                      display: "flex",
                      alignItems: "center",
                      gap: "8px",
                      flexWrap: "wrap",
                      width: "100%",
                      padding: 0,
                      border: "none",
                      background: "transparent",
                      textAlign: "left",
                      cursor: "pointer",
                    }}
                  >
                    <span
                      className={loopStatusDotClass(loop.status)}
                      aria-hidden
                    />
                    <span className="chip">{loop.kind}</span>
                    <span className={loopStatusPillClass(loop.status)}>
                      {loop.status}
                    </span>
                    <span className="chip mono">
                      {loop.current_iteration}/{loop.max_iterations}
                    </span>
                    {rowReviewer && (
                      <span
                        className="chip mono"
                        data-loop-reviewer-badge
                        title="Cross-model reviewer"
                        style={{ border: "1px solid var(--line)" }}
                      >
                        review: {rowReviewer}
                      </span>
                    )}
                    {loop.goal && (
                      <span
                        style={{
                          fontSize: "12.5px",
                          fontWeight: 500,
                          color: "var(--text)",
                        }}
                      >
                        {loop.goal}
                      </span>
                    )}
                    <span className="meta" style={{ marginLeft: "auto" }}>
                      {shortTime(loop.created_at)}
                    </span>
                  </button>

                  {loop.verify_command && (
                    <div className="meta mono" style={{ whiteSpace: "normal" }}>
                      cmd: {loop.verify_command}
                    </div>
                  )}

                  {loop.reason && (
                    <div className="meta" style={{ whiteSpace: "normal" }}>
                      {loop.reason}
                    </div>
                  )}

                  {isExpanded && (
                    <div
                      style={{
                        display: "flex",
                        flexDirection: "column",
                        gap: "6px",
                        paddingTop: "6px",
                        borderTop: "1px solid var(--line-soft)",
                      }}
                    >
                      {iterState === "loading" ? (
                        <div className="meta">Loading iterations…</div>
                      ) : !iterState || iterState.length === 0 ? (
                        <div className="meta">No iteration steps recorded yet.</div>
                      ) : (
                        iterState.map((it) => (
                          <div
                            key={it.id}
                            style={{
                              display: "flex",
                              flexDirection: "column",
                              gap: "3px",
                              padding: "6px 8px",
                              borderRadius: "var(--r-sm)",
                              background: "var(--surface)",
                              border: "1px solid var(--line-soft)",
                            }}
                          >
                            <div
                              style={{
                                display: "flex",
                                alignItems: "center",
                                gap: "6px",
                                flexWrap: "wrap",
                              }}
                            >
                              <span className="chip mono">
                                #{it.iteration}
                              </span>
                              <span className="chip">{it.phase}</span>
                              <span
                                className={
                                  "pill " +
                                  (it.passed ? "pill-live" : "pill-crit")
                                }
                              >
                                {it.passed ? "passed" : "failed"}
                              </span>
                              <span className="meta" style={{ marginLeft: "auto" }}>
                                {shortTime(it.finished_at || it.started_at)}
                              </span>
                            </div>
                            {it.summary && (
                              <div
                                style={{
                                  fontSize: "12px",
                                  color: "var(--text-2)",
                                  whiteSpace: "pre-wrap",
                                  overflowWrap: "anywhere",
                                }}
                              >
                                {it.summary}
                              </div>
                            )}
                            {it.error && (
                              <div
                                className="mono"
                                style={{
                                  fontSize: "11.5px",
                                  color: "var(--crit)",
                                  whiteSpace: "pre-wrap",
                                  overflowWrap: "anywhere",
                                }}
                              >
                                {it.error}
                              </div>
                            )}
                          </div>
                        ))
                      )}
                    </div>
                  )}
                </div>
              );
            })
          )}
        </div>
      )}
    </div>
  );
}

