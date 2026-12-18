import { useState, useEffect, useRef, type CSSProperties } from "react";
import {
  api,
  safeHttpUrl,
  type ChildTask,
  type CompanionAccess,
  type CreateThreadTaskRequest,
  type QuestionItem,
  type PackSquadRoleRef,
  type Project,
  type SecretRequest,
  type Thread,
  type ThreadPullRequest,
  type ThreadSendRecord,
  type UserQuestion,
} from "./api";
import {
  IDLE_PR_ACTION_STATE,
  isActionablePull,
  prActionConfirmLabel,
  type PrActionKind,
  type PrActionUiState,
} from "./prActions";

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

// --- P14: Private Secret Request Card ---------------------------------------

export function SecretRequestCard({
  req,
  onSubmit,
  onCancel,
  onError,
}: {
  req: SecretRequest;
  onSubmit: (reqId: string, value: string) => Promise<void>;
  onCancel: (reqId: string, reason?: string) => Promise<void>;
  onError: (message: string) => void;
}) {
  const [value, setValue] = useState("");
  const [show, setShow] = useState(false);
  const [busy, setBusy] = useState(false);

  const handleSubmit = async (ev: React.FormEvent): Promise<void> => {
    ev.preventDefault();
    if (!value || busy) return;
    const toSend = value;
    // Clear local React state immediately so secret bytes do not linger in memory.
    setValue("");
    setShow(false);
    setBusy(true);
    try {
      await onSubmit(req.id, toSend);
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const handleCancel = async (): Promise<void> => {
    if (busy) return;
    setValue("");
    setShow(false);
    setBusy(true);
    try {
      await onCancel(req.id, "cancelled by operator");
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <form
      className="secret-card"
      data-secret-card={req.id}
      autoComplete="off"
      onSubmit={(ev) => void handleSubmit(ev)}
    >
      <div className="secret-head">
        <span className="pill pill-stopping">secret needed</span>
        {req.reuse_scope === "turn" && (
          <span
            className="pill pill-turn-lease"
            data-secret-reuse-scope="turn"
            title="Reusable across approved host_exec calls in this turn; auto-revoked when the turn ends"
          >
            turn lease
          </span>
        )}
        <span className="secret-label">{req.label}</span>
        {req.expires_at && (
          <span className="meta secret-exp">expires {shortTime(req.expires_at)}</span>
        )}
      </div>
      {req.reason && <div className="secret-reason">{req.reason}</div>}
      <div className="secret-input-row">
        <input
          type="text"
          className={"input secret-input" + (show ? "" : " secret-masked")}
          name={`wb-opaque-${req.id}`}
          data-secret-input={req.id}
          value={value}
          onChange={(ev) => setValue(ev.target.value)}
          placeholder={req.placeholder || "Enter secret value…"}
          autoComplete="off"
          autoCorrect="off"
          autoCapitalize="off"
          spellCheck={false}
          aria-autocomplete="none"
          data-lpignore="true"
          data-1p-ignore="true"
          data-bwignore="true"
          data-form-type="other"
          disabled={busy}
        />
        <button
          type="button"
          className="btn btn-quiet"
          onClick={() => setShow((s) => !s)}
          disabled={busy}
          aria-label={show ? "hide secret" : "show secret"}
        >
          {show ? "Hide" : "Show"}
        </button>
      </div>
      <div className="secret-foot">
        <span className="meta">
          {req.reuse_scope === "turn"
            ? "Stored only in keychain; reusable across approved host_exec calls this turn, then auto-revoked."
            : "Stored only in keychain; never written to chat or database."}
        </span>
        <div className="secret-actions">
          <button
            type="button"
            className="btn btn-quiet"
            data-secret-cancel={req.id}
            disabled={busy}
            onClick={() => void handleCancel()}
          >
            Cancel
          </button>
          <button
            type="submit"
            className="btn btn-warn"
            data-secret-submit={req.id}
            disabled={busy || value.length === 0}
          >
            {busy ? "Saving…" : "Submit privately"}
          </button>
        </div>
      </div>
    </form>
  );
}

// --- P12: Linked Pull Requests Bar ------------------------------------------

/**
 * A pull that still needs attention (open, unmerged, not yet settled) stays
 * front and center. Everything else (merged / closed / settled) is "settled"
 * and may collapse behind the quiet settled toggle when the bar is busy.
 */
function isSettledPr(pr: ThreadPullRequest): boolean {
  return (
    pr.merged || pr.pr_state === "closed" || pr.watch_state === "settled"
  );
}

/**
 * Failing CI or poll errors float to the top of the open PR list so an urgent
 * broken PR is never hidden behind the 1-line overflow fold.
 */
function isFailingPr(pr: ThreadPullRequest): boolean {
  return (
    pr.ci_state === "failure" ||
    pr.ci_state === "error" ||
    Boolean(pr.last_poll_error)
  );
}

export interface PrActionChipHandlers {
  /** First click on an action button: arm (destructive) or execute. */
  onActionClick: (prId: string, kind: PrActionKind) => void;
  /** Esc/Cancel on an armed action: disarm, keep any busy submission. */
  onActionDisarm: (prId: string) => void;
  /** Enter in the armed request-changes note: execute with that note. */
  onActionNoteSubmit: (prId: string, note: string) => void;
  /** The chip's current two-click confirm state. */
  getState: (prId: string) => PrActionUiState;
  /**
   * Second-click merge: carries the selected merge method and whether the
   * head branch should be deleted after merge (delete_branch).
   */
  onActionMerge?: (
    prId: string,
    opts: { merge_method: "merge" | "squash" | "rebase"; delete_branch: boolean },
  ) => void;
}

export function ThreadPullsBar({
  pulls,
  linkOpen,
  onCloseLink,
  onLink,
  onUnlink,
  onWatch,
  onUnwatch,
  onPullAction,
  prActionError = null,
  onDismissActionError,
  actionHandlers = null,
  viewerLogin = "",
  defaultActiveExpanded = false,
}: {
  pulls: ThreadPullRequest[];
  /**
   * Login of the Gitea user behind Kit's token (optional). A pull whose
   * `author` matches this login is self-authored: Gitea rejects approval of
   * your own PR with 422, so the chip hides Approve/Reject and shows a quiet
   * "Your PR" marker instead.
   */
  viewerLogin?: string;
  linkOpen: boolean;
  onCloseLink: () => void;
  onLink: (url: string) => Promise<boolean>;
  onUnlink: (prId: string) => Promise<void>;
  onWatch: (prId: string) => Promise<void>;
  onUnwatch: (prId: string) => Promise<void>;
  /** The REST call for an inline action (approve/request_changes/merge/close). */
  onPullAction?: (
    prId: string,
    action: PrActionKind,
    note?: string,
    opts?: { merge_method?: "merge" | "squash" | "rebase"; delete_branch?: boolean },
  ) => Promise<void>;
  /** A failed inline action message, rendered as a compact error row. */
  prActionError?: string | null;
  /** Dismiss the inline-action error row. */
  onDismissActionError?: () => void;
  /** Two-click confirm state machine + note input, wired from ThreadView. */
  actionHandlers?: PrActionChipHandlers | null;
  /** Initial expanded state for the open-PR overflow drawer (defaults to false). */
  defaultActiveExpanded?: boolean;
}) {
  const [url, setUrl] = useState("");
  const [busy, setBusy] = useState(false);
  const [clearingSettled, setClearingSettled] = useState(false);
  const [armedNote, setArmedNote] = useState("");
  // Merge options for the second-click confirm: method + delete-branch.
  const [mergeOpts, setMergeOpts] = useState<
    Record<string, { method: "merge" | "squash" | "rebase"; deleteBranch: boolean }>
  >({});
  // Open/active PRs stay locked to 1 line by default so a burst of 5–10 open
  // PRs never swallows the chat viewport; operators can expand a bounded
  // scrollable drawer on demand.
  const [activeExpanded, setActiveExpanded] = useState(defaultActiveExpanded);
  // Settled PRs (merged/closed/settled) collapse behind a quiet toggle so
  // open PRs stay front and center. Collapsed by default; the user can expand.
  const [settledExpanded, setSettledExpanded] = useState(false);

  const activePulls = pulls.filter((pr) => !isSettledPr(pr));
  const settledPulls = pulls.filter(isSettledPr);

  useEffect(() => {
    if (activePulls.length <= 1 && activeExpanded) {
      setActiveExpanded(false);
    }
  }, [activePulls.length, activeExpanded]);

  if (pulls.length === 0 && !linkOpen) {
    return null;
  }

  // Float failing CI / poll-error PRs to the front while preserving relative
  // order within each group so urgent failures are never hidden behind the fold.
  const orderedActivePulls = [
    ...activePulls.filter(isFailingPr),
    ...activePulls.filter((pr) => !isFailingPr(pr)),
  ];
  const isPrActionActive = (pr: ThreadPullRequest): boolean => {
    if (
      onPullAction === undefined ||
      actionHandlers === null ||
      !isActionablePull(pr)
    ) {
      return false;
    }
    const st = actionHandlers.getState(pr.id) ?? IDLE_PR_ACTION_STATE;
    return st.armed !== null || st.busy !== null;
  };
  const hasActiveOverflow = orderedActivePulls.length > 1;
  // When collapsed, render only the lead open PR plus any PR with an armed or
  // in-flight action so an operator never loses an active confirmation.
  const visibleActivePulls =
    !hasActiveOverflow || activeExpanded
      ? orderedActivePulls
      : [
          orderedActivePulls[0],
          ...orderedActivePulls.slice(1).filter(isPrActionActive),
        ];
  const hiddenActiveCount = orderedActivePulls.length - visibleActivePulls.length;
  const visibleActiveIds = new Set(visibleActivePulls.map((pr) => pr.id));
  const hiddenFailingCount = orderedActivePulls.filter(
    (pr) => !visibleActiveIds.has(pr.id) && isFailingPr(pr),
  ).length;
  const showActiveToggle =
    hasActiveOverflow && (activeExpanded || hiddenActiveCount > 0);
  const useActiveScrollBox =
    hasActiveOverflow && (activeExpanded || visibleActivePulls.length > 1);

  // Collapse settled PRs when (a) at least one active PR sits alongside them,
  // or (b) there are 2+ of them. A lone settled PR on a quiet thread renders
  // directly (backwards compatible).
  const hasSettledDrawer =
    settledPulls.length > 0 &&
    (activePulls.length > 0 || settledPulls.length >= 2);
  const collapseSettled = hasSettledDrawer && !settledExpanded;
  const mergedCount = settledPulls.filter((pr) => pr.merged).length;
  const allSettledMerged =
    settledPulls.length > 0 && mergedCount === settledPulls.length;
  const settledToggleLabel = allSettledMerged
    ? `${settledPulls.length} merged`
    : `${settledPulls.length} settled`;

  const clearSettled = async (): Promise<void> => {
    if (clearingSettled || settledPulls.length === 0) return;
    setClearingSettled(true);
    try {
      for (const pr of settledPulls) {
        await onUnlink(pr.id);
      }
    } finally {
      setClearingSettled(false);
    }
  };

  const submitLink = async (ev: React.FormEvent): Promise<void> => {
    ev.preventDefault();
    const trimmed = url.trim();
    if (!trimmed || busy) return;
    setBusy(true);
    try {
      const ok = await onLink(trimmed);
      if (ok) {
        setUrl("");
        onCloseLink();
      }
    } finally {
      setBusy(false);
    }
  };

  const renderPullRow = (pr: ThreadPullRequest) => {
    // Audit #2 P1: a compromised/malformed backend response must
    // never render a `javascript:` link — unsafe URLs degrade to a
    // non-clickable chip title instead of an anchor.
    const safeWebUrl = safeHttpUrl(pr.web_url) ?? "";
    const isSettled = isSettledPr(pr);
    const isWatching = !isSettled && pr.watch_state === "watching";
    const ciFail = isFailingPr(pr);
    const ciGood = pr.ci_state === "success" || pr.merged;
    const showActions =
      onPullAction !== undefined &&
      actionHandlers !== null &&
      isActionablePull(pr);
    const st = showActions
      ? (actionHandlers?.getState(pr.id) ?? IDLE_PR_ACTION_STATE)
      : IDLE_PR_ACTION_STATE;
    const busyKind = st.busy !== null;
    const noteArmed = showActions && st.armed === "request_changes";
    const mergeArmed = showActions && st.armed === "merge";
    const closeArmed = showActions && st.armed === "close";
    const isSettledWatch = pr.watch_state === "settled";
    // Gitea rejects approving your own PR with 422, so a
    // self-authored PR hides Approve/Reject entirely.
    const viewerIsAuthor =
      Boolean(pr.author) &&
      Boolean(viewerLogin) &&
      pr.author!.trim().toLowerCase() === viewerLogin.trim().toLowerCase();
    const kinds = viewerIsAuthor
      ? (["merge", "close"] as const)
      : (["approve", "merge", "request_changes", "close"] as const);
    const opts = mergeOpts[pr.id] ?? {
      method: "merge" as const,
      deleteBranch: true,
    };

    return (
      <div
        key={pr.id}
        className={
          "pr-chip" +
          (isWatching ? " pr-chip-watching" : "") +
          (isSettled ? " pr-chip-settled" : "") +
          (st.armed !== null ? " pr-chip-armed" : "")
        }
        data-thread-pr={pr.id}
      >
        <div className="pr-chip-main">
          <span
            className={
              "dot " +
              (ciFail
                ? "dot-crit"
                : isWatching
                  ? "dot-live"
                  : ciGood
                    ? "dot-good"
                    : "dot-idle")
            }
            aria-hidden
          />
          {safeWebUrl !== "" ? (
            <a
              href={safeWebUrl}
              target="_blank"
              rel="noopener noreferrer"
              className="pr-chip-link"
              title={pr.title || safeWebUrl}
            >
              <span className="mono pr-chip-num">#{pr.number}</span>
              {pr.title && <span className="pr-chip-title">{pr.title}</span>}
            </a>
          ) : (
            // Unsafe/missing URL: show the chip without a navigable link.
            <span className="pr-chip-link" title={pr.title || "link unavailable"}>
              <span className="mono pr-chip-num">#{pr.number}</span>
              {pr.title && <span className="pr-chip-title">{pr.title}</span>}
            </span>
          )}
          {pr.merged ? (
            <span className="pill pill-live pr-status-pill">merged</span>
          ) : pr.pr_state === "closed" ? (
            <span className="pill pill-muted pr-status-pill">closed</span>
          ) : pr.ci_state && pr.ci_state !== "unknown" ? (
            <span
              className={
                "pill pr-status-pill " +
                (ciFail
                  ? "pill-crit"
                  : pr.ci_state === "success"
                    ? "pill-live"
                    : "pill-muted")
              }
            >
              CI{" "}
              {pr.ci_state === "success"
                ? "passed"
                : pr.ci_state === "failure"
                  ? "failing"
                  : pr.ci_state === "pending"
                    ? "pending"
                    : pr.ci_state}
            </span>
          ) : null}
          {isSettledWatch && !pr.merged && pr.pr_state !== "closed" && (
            <span className="pill pill-muted pr-status-pill">settled</span>
          )}
          {pr.last_poll_error && (
            <span className="pill pill-crit pr-status-pill" title={pr.last_poll_error}>
              poll error
            </span>
          )}
        </div>
        <span className="pr-chip-controls">
          {showActions && viewerIsAuthor && (
            <span
              className="pill pill-muted pr-status-pill"
              title="Gitea forbids approving your own pull request"
              data-pr-your-pr={pr.id}
            >
              Your PR
            </span>
          )}
          {showActions && (
            <span className="pr-chip-actions">
              {kinds.map((kind) => {
                const armed = st.armed === kind;
                const isBusy = st.busy === kind;
                return (
                  <button
                    key={kind}
                    type="button"
                    className={
                      "pr-action-btn pr-action-" +
                      kind +
                      (armed ? " pr-action-armed" : "")
                    }
                    data-pr-action={kind}
                    data-pr-action-target={pr.id}
                    data-pr-action-confirm={armed ? "true" : undefined}
                    data-pr-action-armed={armed ? "true" : undefined}
                    disabled={busyKind && !isBusy}
                    title={
                      kind === "approve"
                        ? "Approve this PR"
                        : kind === "request_changes"
                          ? "Request changes (two clicks; optional note)"
                          : kind === "merge"
                            ? "Merge this PR (two clicks to confirm)"
                            : "Close this PR (two clicks to confirm)"
                    }
                    onKeyDown={(ev) => {
                      if (ev.key === "Escape") {
                        actionHandlers?.onActionDisarm(pr.id);
                        setArmedNote("");
                      }
                    }}
                    onClick={() => {
                      if (armed && kind === "request_changes") {
                        const note = armedNote;
                        setArmedNote("");
                        actionHandlers?.onActionNoteSubmit(pr.id, note);
                        return;
                      }
                      if (armed && kind === "merge") {
                        // Second click on Merge: execute with the
                        // selected merge method + delete-branch.
                        setArmedNote("");
                        actionHandlers?.onActionMerge?.(pr.id, {
                          merge_method: opts.method,
                          delete_branch: opts.deleteBranch,
                        });
                        return;
                      }
                      setArmedNote("");
                      actionHandlers?.onActionClick(pr.id, kind);
                    }}
                  >
                    {isBusy
                      ? "…"
                      : armed
                        ? prActionConfirmLabel(kind)
                        : kind === "approve"
                          ? "Approve"
                          : kind === "request_changes"
                            ? "Reject"
                            : kind === "merge"
                              ? "Merge"
                              : "Close"}
                  </button>
                );
              })}
            </span>
          )}
          {showActions && <span className="pr-chip-divider" aria-hidden />}
          {!isSettled && (
            <button
              type="button"
              className={
                "pr-action-btn pr-action-watch" +
                (isWatching ? " pr-action-watch-on" : "")
              }
              data-pr-watch={pr.id}
              onClick={() =>
                void (isWatching ? onUnwatch(pr.id) : onWatch(pr.id))
              }
              title={
                isWatching
                  ? "Stop watching this PR and return thread to inbox"
                  : "Watch this PR for CI, comments, conflicts, or merge"
              }
            >
              {isWatching ? "Watching" : "Watch"}
            </button>
          )}
          <button
            type="button"
            className="pr-action-btn pr-action-unlink"
            data-pr-unlink={pr.id}
            aria-label={`unlink pull request #${pr.number}`}
            title="Unlink PR"
            onClick={() => void onUnlink(pr.id)}
          >
            ×
          </button>
        </span>
        {(mergeArmed || noteArmed || closeArmed) && (
          <div className="pr-chip-confirm-bar">
            {mergeArmed && (
              <span className="pr-merge-opts" data-pr-merge-opts={pr.id}>
                <select
                  className="pr-merge-method"
                  data-pr-merge-method
                  aria-label="merge method"
                  value={opts.method}
                  onChange={(ev) =>
                    setMergeOpts((m) => ({
                      ...m,
                      [pr.id]: {
                        ...opts,
                        method: ev.target.value as "merge" | "squash" | "rebase",
                      },
                    }))
                  }
                >
                  <option value="merge">merge</option>
                  <option value="squash">squash</option>
                  <option value="rebase">rebase</option>
                </select>
                <label
                  className="pr-delete-branch"
                  title="Delete the head branch after merging"
                >
                  <input
                    type="checkbox"
                    data-pr-delete-branch
                    checked={opts.deleteBranch}
                    onChange={(ev) =>
                      setMergeOpts((m) => ({
                        ...m,
                        [pr.id]: {
                          ...opts,
                          deleteBranch: ev.target.checked,
                        },
                      }))
                    }
                  />
                  Delete branch
                </label>
              </span>
            )}
            {noteArmed && (
              <input
                className="pr-action-note"
                data-pr-action-note
                placeholder="Optional note (Enter to send, Esc to cancel)"
                value={armedNote}
                autoFocus
                onChange={(ev) => setArmedNote(ev.target.value)}
                onKeyDown={(ev) => {
                  if (ev.key === "Enter") {
                    ev.preventDefault();
                    const note = armedNote;
                    setArmedNote("");
                    actionHandlers?.onActionNoteSubmit(pr.id, note);
                  } else if (ev.key === "Escape") {
                    actionHandlers?.onActionDisarm(pr.id);
                    setArmedNote("");
                  }
                }}
              />
            )}
            {(mergeArmed || closeArmed) && (
              <button
                type="button"
                className="pr-action-cancel"
                data-pr-action-cancel={pr.id}
                onClick={() => {
                  actionHandlers?.onActionDisarm(pr.id);
                  setArmedNote("");
                }}
              >
                Cancel
              </button>
            )}
          </div>
        )}
      </div>
    );
  };

  const directPulls =
    orderedActivePulls.length > 0
      ? visibleActivePulls
      : hasSettledDrawer
        ? []
        : settledPulls;

  return (
    <div className="op-strip" data-thread-pulls>
      {prActionError !== null && (
        <div className="pr-action-error" data-pr-action-error role="alert">
          <span className="pr-action-error-text">{prActionError}</span>
          {onDismissActionError && (
            <button
              type="button"
              className="pr-action-error-dismiss"
              data-pr-action-error-dismiss
              onClick={onDismissActionError}
            >
              Dismiss
            </button>
          )}
        </div>
      )}
      {directPulls.length > 0 && (
        <div
          className={
            "pr-chip-list" + (useActiveScrollBox ? " pr-chip-list-scroll" : "")
          }
        >
          {directPulls.map(renderPullRow)}
        </div>
      )}
      {(showActiveToggle || hasSettledDrawer) && (
        <div className="pr-bar-footer">
          {showActiveToggle && (
            <button
              type="button"
              className={
                "pr-active-toggle" +
                (activeExpanded ? " pr-active-toggle-open" : "")
              }
              data-pr-active-toggle={activeExpanded ? "expanded" : "collapsed"}
              aria-expanded={activeExpanded}
              title={
                activeExpanded
                  ? "Collapse open pull requests to 1 row"
                  : `Show ${hiddenActiveCount} more open pull request${hiddenActiveCount === 1 ? "" : "s"}${
                      hiddenFailingCount > 0
                        ? ` (${hiddenFailingCount} failing)`
                        : ""
                    }`
              }
              onClick={() => setActiveExpanded((open) => !open)}
            >
              <span aria-hidden className="pr-settled-chevron">
                {activeExpanded ? "▾" : "▸"}
              </span>
              {activeExpanded ? "Show fewer" : `+${hiddenActiveCount} more open`}
            </button>
          )}
          {showActiveToggle && hasSettledDrawer && (
            <span className="pr-bar-footer-sep" aria-hidden>
              ·
            </span>
          )}
          {hasSettledDrawer && (
            <>
              <button
                type="button"
                className={
                  "pr-settled-toggle" +
                  (settledExpanded ? " pr-settled-toggle-open" : "")
                }
                data-pr-settled-toggle={collapseSettled ? "collapsed" : "expanded"}
                aria-expanded={!collapseSettled}
                title={
                  collapseSettled
                    ? `Show ${settledPulls.length} settled pull request${settledPulls.length === 1 ? "" : "s"}`
                    : "Collapse settled pull requests"
                }
                onClick={() => setSettledExpanded((open) => !open)}
              >
                <span aria-hidden className="pr-settled-chevron">
                  {collapseSettled ? "▸" : "▾"}
                </span>
                {settledToggleLabel}
              </button>
              <button
                type="button"
                className="pr-settled-clear"
                data-pr-settled-clear
                disabled={clearingSettled}
                aria-label={`Clear ${settledPulls.length} settled pull request${settledPulls.length === 1 ? "" : "s"}`}
                title={`Unlink all ${settledPulls.length} ${allSettledMerged ? "merged" : "settled"} PR${settledPulls.length === 1 ? "" : "s"}`}
                onClick={() => void clearSettled()}
              >
                {clearingSettled ? "Clearing…" : "Clear"}
              </button>
            </>
          )}
        </div>
      )}
      {hasSettledDrawer && settledExpanded && (
        <div className="pr-chip-list pr-chip-list-settled pr-chip-list-scroll">
          {settledPulls.map(renderPullRow)}
        </div>
      )}
      {linkOpen && (
        <form
          className="pr-link-form"
          data-pr-link-form
          onSubmit={(ev) => void submitLink(ev)}
        >
          <input
            type="url"
            className="input pr-link-input"
            data-pr-link-input
            value={url}
            onChange={(ev) => setUrl(ev.target.value)}
            placeholder="Paste pull request URL (e.g. https://git.example/org/repo/pulls/42)"
            disabled={busy}
            autoFocus
          />
          <button
            type="submit"
            className="btn btn-primary"
            disabled={busy || url.trim() === ""}
          >
            {busy ? "Linking…" : "Link PR"}
          </button>
          <button
            type="button"
            className="btn btn-quiet"
            onClick={onCloseLink}
            disabled={busy}
          >
            Cancel
          </button>
        </form>
      )}
    </div>
  );
}

// --- P11: Inline Sub-Agents (Child Tasks) Bar -------------------------------

function packSourceRank(source: string): number {
  switch (source) {
    case "project":
      return 3;
    case "user":
      return 2;
    case "builtin":
      return 1;
    default:
      return 0;
  }
}

function dedupeSquadRoles(roles: PackSquadRoleRef[]): PackSquadRoleRef[] {
  const byId = new Map<string, PackSquadRoleRef>();
  for (const r of roles) {
    const existing = byId.get(r.id);
    if (!existing) {
      byId.set(r.id, r);
      continue;
    }
    const rRank = packSourceRank(r.pack_source);
    const eRank = packSourceRank(existing.pack_source);
    if (rRank > eRank || (rRank === eRank && r.pack_id < existing.pack_id)) {
      byId.set(r.id, r);
    }
  }
  return Array.from(byId.values());
}

function formatElapsedDuration(ms: number): string {
  const totalSec = Math.max(0, Math.floor(ms / 1000));
  if (totalSec < 60) return `${totalSec}s`;
  const mins = Math.floor(totalSec / 60);
  const secs = totalSec % 60;
  if (mins < 60) return `${mins}m ${secs < 10 ? "0" : ""}${secs}s`;
  const hrs = Math.floor(mins / 60);
  const remMins = mins % 60;
  return `${hrs}h ${remMins < 10 ? "0" : ""}${remMins}m`;
}

function taskDurationMs(ct: ChildTask, nowMs: number): number | null {
  const start = Date.parse(ct.created_at);
  if (Number.isNaN(start)) return null;
  if (ct.state === "queued" || ct.state === "running") {
    return Math.max(0, nowMs - start);
  }
  const end = Date.parse(ct.updated_at);
  if (Number.isNaN(end)) return null;
  return Math.max(0, end - start);
}

function formatHarnessModel(ct: ChildTask): string {
  const h = (ct.harness_id ?? "").trim();
  const m = (ct.model ?? "").trim();
  if (h && m && m !== h) return `${h} · ${m}`;
  if (m) return m;
  if (h) return h;
  return "inherited";
}

interface HoverAnchor {
  taskId: string;
  top: number;
  left: number;
  bottom: number;
}

// resolveSubagentsCollapse is the pure transition resolver behind
// ChildTasksBar's auto-collapse behavior (unit-tested in
// OperatorPanels.test.tsx without a DOM): an idle stack (activeCount === 0)
// always folds the rail into the compact pill; an idle->active transition
// re-expands it so live work is instantly visible; otherwise the operator's
// current (possibly manual) choice is respected.
export interface SubagentsCollapseState {
  collapsed: boolean;
  autoCollapsed: boolean;
  prevHasActive: boolean | null;
}

export function resolveSubagentsCollapse(
  prev: SubagentsCollapseState,
  hasActive: boolean,
  manualPreference?: boolean,
): SubagentsCollapseState {
  if (!hasActive) {
    // Real 1 -> 0 transition: the auto-collapse always wins over a stale
    // manual preference; steady idle honors the operator's manual choice.
    if (prev.prevHasActive === true) {
      return { collapsed: true, autoCollapsed: true, prevHasActive: false };
    }
    const collapsed = manualPreference !== undefined ? manualPreference : true;
    return {
      collapsed,
      autoCollapsed: manualPreference === undefined,
      prevHasActive: false,
    };
  }
  const expanded = prev.prevHasActive === false ? false : prev.collapsed;
  return { collapsed: expanded, autoCollapsed: false, prevHasActive: true };
}

/**
 * Session-scoped map of explicit manual expand/collapse choices keyed by
 * parent thread id. Survives a `key={parentId}` remount of ChildTasksBar so
 * the operator's choice is preserved across remounts and the child -> Main
 * switch. Cleared on real 0 <-> >0 hasActive transitions.
 */
const subagentsCollapsedPrefByParent = new Map<string, boolean>();

/** Test helper: forget every stored manual collapse preference. */
export function resetSubagentsCollapsePreferenceForTests(): void {
  subagentsCollapsedPrefByParent.clear();
}

export function ChildTasksBar({
  tasks,
  activeThreadId,
  parentThreadId: parentThreadIdProp,
  parentThreadTitle,
  childTitlesById,
  squadRoles = [],
  parentRunning = false,
  readOnly = false,
  onOpenThread,
  onCancelTask,
  onDelegateTask,
  openDelegateSignal = 0,
}: {
  tasks: ChildTask[];
  activeThreadId?: string;
  parentThreadId?: string;
  parentThreadTitle?: string;
  childTitlesById?: Record<string, string>;
  squadRoles?: PackSquadRoleRef[];
  parentRunning?: boolean;
  readOnly?: boolean;
  onOpenThread: (childThreadId: string) => void;
  onCancelTask: (taskId: string) => Promise<void>;
  onDelegateTask?: (body: CreateThreadTaskRequest) => Promise<void>;
  /** Incremented by the header's More menu to pop open the delegate form. */
  openDelegateSignal?: number;
}) {
  const isNarrowViewport = (): boolean =>
    typeof window !== "undefined" &&
    typeof window.matchMedia === "function" &&
    window.matchMedia("(max-width: 760px)").matches;
  const [stopping, setStopping] = useState<Record<string, boolean>>({});
  const [collapsed, setCollapsed] = useState<boolean>(() => isNarrowViewport());
  // Auto-collapse bookkeeping: while the subagent stack has no active work,
  // the rail folds itself to the compact pill; any 0 <-> >0 activeCount
  // transition re-asserts it. Manual clicks win until the next transition.
  const autoCollapsedRef = useRef(false);
  const prevHasActiveRef = useRef<boolean | null>(null);
  const resolvedParentId =
    parentThreadIdProp || tasks[0]?.parent_thread_id || activeThreadId || "";
  const isViewingChild = Boolean(
    activeThreadId && resolvedParentId && activeThreadId !== resolvedParentId,
  );
  // Transition bookkeeping for viewing a child stream: the rail is
  // force-expanded while the operator inspects a child (the Main switcher
  // lives at the rail's top), so remember the parent rail's collapse state
  // and restore it when the operator returns.
  const prevViewingChildRef = useRef(isViewingChild);
  const prevCollapsedRef = useRef(collapsed);
  // Mirror of the manual toggle, so entering a child stream saves the state
  // the operator last chose (an idle rail's auto-collapse must never clobber
  // it — the return-from-child path restores it verbatim).
  const manualCollapsedRef = useRef(collapsed);
  const manualToggle = (next: boolean): void => {
    manualCollapsedRef.current = next;
    autoCollapsedRef.current = next;
    if (resolvedParentId) {
      // Session-scoped preference: survives remounts (key={parentId}) and the
      // child -> Main switch, so the operator's choice is never lost.
      subagentsCollapsedPrefByParent.set(resolvedParentId, next);
    }
    setCollapsed(next);
  };
  const [archiveOpen, setArchiveOpen] = useState(false);
  const [delegateOpen, setDelegateOpen] = useState(false);
  const [roleId, setRoleId] = useState("");
  const [prompt, setPrompt] = useState("");
  const [delegating, setDelegating] = useState(false);
  const [hovered, setHovered] = useState<HoverAnchor | null>(null);
  const [nowMs, setNowMs] = useState(() => Date.now());

  const prevParentRef = useRef<string | null>(resolvedParentId || null);
  useEffect(() => {
    // Adopt the session-scoped manual preference on mount / parent switch so a
    // transient key={swarmParentId} remount never wipes the operator's choice.
    const pref = resolvedParentId
      ? subagentsCollapsedPrefByParent.get(resolvedParentId)
      : undefined;
    if (pref !== undefined) {
      setCollapsed(pref);
      manualCollapsedRef.current = pref;
      autoCollapsedRef.current = pref;
    }
    if (
      resolvedParentId &&
      prevParentRef.current &&
      resolvedParentId !== prevParentRef.current
    ) {
      setStopping({});
      setCollapsed(false); // the new parent's subagent stack starts visible
      manualCollapsedRef.current = false;
      autoCollapsedRef.current = false;
      prevHasActiveRef.current = null;
      setArchiveOpen(false);
      setDelegateOpen(false);
      setRoleId("");
      setPrompt("");
      setHovered(null);
    }
    if (resolvedParentId) {
      prevParentRef.current = resolvedParentId;
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [resolvedParentId]);

  // The header's More menu can request the delegate form from anywhere in the
  // header (Track A P0-9): each increment of openDelegateSignal expands the
  // rail popover with the delegate form open.
  useEffect(() => {
    if (openDelegateSignal > 0) {
      setCollapsed(false);
      setDelegateOpen(true);
      // The signal outranks auto-collapse: mark the rail as operator-
      // expanded so an idle rail's auto-collapse doesn't fold the just-opened
      // delegate form away on the next hasActive transition tick.
      autoCollapsedRef.current = false;
    }
  }, [openDelegateSignal]);

  const activeTasks = tasks.filter(
    (t) => t.state === "queued" || t.state === "running",
  );
  const archivedTasks = tasks
    .filter((t) => t.state !== "queued" && t.state !== "running")
    .sort((a, b) =>
      (b.updated_at || b.created_at).localeCompare(
        a.updated_at || a.created_at,
      ),
    );

  const hasActive = activeTasks.length > 0;
  // Auto-collapse: idle (activeCount === 0) folds the rail into the compact
  // pill; an idle->active transition expands it so live work is instantly
  // visible. Both fire only on the transition, so a manual expand/collapse
  // click is respected until active-vs-idle flips again. While the operator is
  // inspecting a child stream the rail must stay expanded (the Main switcher
  // lives at its top), so the auto-collapse never folds the idle rail in that
  // view — it re-asserts as soon as the operator returns to the parent.
  useEffect(() => {
    if (isViewingChild) {
      if (prevViewingChildRef.current) {
        // Still viewing the child: stay force-expanded and track the live
        // head count so returning to the parent resolves correctly.
        prevHasActiveRef.current = hasActive;
        setCollapsed(false);
        return;
      }
      // Transition false -> true: save where the parent rail stood, mark the
      // view, and force-expand so the Main switcher is always visible while
      // the operator inspects a child stream.
      prevCollapsedRef.current = manualCollapsedRef.current;
      prevViewingChildRef.current = true;
      setCollapsed(false);
      return;
    }
    if (prevViewingChildRef.current) {
      // Transition true -> false: return to the parent stream and restore
      // the rail's saved collapse state — expanded when work is live, the
      // saved (auto-)collapse when the stack went idle.
      prevViewingChildRef.current = false;
      const restored = hasActive ? false : prevCollapsedRef.current;
      prevHasActiveRef.current = hasActive;
      manualCollapsedRef.current = restored;
      autoCollapsedRef.current = restored;
      setCollapsed(restored);
      return;
    }
    // Parent stream with no child-view transition: the normal auto-collapse
    // resolver runs. Steady idle honors the session-scoped manual preference
    // (so a manual expand survives spurious 0 -> 1 -> 0 replay pulses and any
    // remount); real 0 <-> >0 transitions re-assert and clear the preference.
    const manualPref = resolvedParentId
      ? subagentsCollapsedPrefByParent.get(resolvedParentId)
      : undefined;
    const next = resolveSubagentsCollapse(
      {
        collapsed,
        autoCollapsed: autoCollapsedRef.current,
        prevHasActive: prevHasActiveRef.current,
      },
      hasActive,
      manualPref,
    );
    prevHasActiveRef.current = next.prevHasActive;
    autoCollapsedRef.current = next.autoCollapsed;
    manualCollapsedRef.current = next.collapsed;
    if (
      resolvedParentId &&
      prevHasActiveRef.current !== null &&
      manualPref !== undefined &&
      manualPref !== next.prevHasActive // real 0 <-> >0 flip: transition wins
    ) {
      subagentsCollapsedPrefByParent.delete(resolvedParentId);
    }
    setCollapsed(next.collapsed);
    // `collapsed` is intentionally excluded from the deps: a manual toggle
    // must win until the next active-vs-idle transition re-asserts it.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [hasActive, isViewingChild]);

  useEffect(() => {
    if (!hasActive) return;
    setNowMs(Date.now());
    const timer = window.setInterval(() => {
      setNowMs(Date.now());
    }, 1000);
    return () => window.clearInterval(timer);
  }, [hasActive]);

  // If the operator switches directly to an archived sub-agent stream, auto-open
  // the Archive drawer so the highlighted active row is immediately visible.
  const viewingArchivedId = archivedTasks.find(
    (t) => t.child_thread_id && t.child_thread_id === activeThreadId,
  )?.id;
  useEffect(() => {
    if (viewingArchivedId) {
      setArchiveOpen(true);
    }
  }, [viewingArchivedId]);

  useEffect(() => {
    if (collapsed) {
      setHovered(null);
    }
  }, [collapsed]);

  const dedupedRoles = dedupeSquadRoles(squadRoles);
  const canDelegate = !readOnly && Boolean(onDelegateTask);
  const hasStack = tasks.length > 0 || isViewingChild;

  if (!hasStack && !canDelegate) {
    return null;
  }

  const stop = async (taskId: string): Promise<void> => {
    setStopping((m) => ({ ...m, [taskId]: true }));
    try {
      await onCancelTask(taskId);
    } finally {
      setStopping((m) => ({ ...m, [taskId]: false }));
    }
  };

  const submitDelegate = async (ev: React.FormEvent): Promise<void> => {
    ev.preventDefault();
    const trimmed = prompt.trim();
    if (!trimmed || !onDelegateTask || delegating) return;
    setDelegating(true);
    try {
      await onDelegateTask({
        prompt: trimmed,
        squad_role: roleId || undefined,
      });
      setPrompt("");
      setDelegateOpen(false);
    } catch {
      // Keep form open and prompt intact on error so operator does not lose text.
    } finally {
      setDelegating(false);
    }
  };

  const failedArchivedCount = archivedTasks.filter(
    (t) => t.state === "failed",
  ).length;

  // When there are 0 child tasks (!hasStack), only render the rail popover
  // when "+ Delegate" from the header's More ▾ menu opened the delegate form.
  if (!hasStack && !delegateOpen) {
    return null;
  }

  // Idle rail: an archived-only stack folds into the compact pill, and the
  // pill is also what shows while the delegate form is open on a 0-task
  // thread. When the operator expands the rail, the head keeps tracking the
  // LIVE working count (attribute `data-child-head-count`) and renders the
  // archived-only badge as text.
  if (collapsed && (hasStack || delegateOpen)) {
    return (
      <aside
        className="subagents-rail subagents-rail-collapsed"
        data-child-tasks-bar
        data-child-tasks-collapsed="true"
        data-subagents-collapsed="true"
      >
        <div className="child-strip-head">
          <button
            type="button"
            className="child-collapse-btn"
            data-child-tasks-collapse
            aria-expanded={false}
            title="Expand sub-agents panel"
            onClick={() => manualToggle(false)}
          >
            <span className="child-collapse-chev" aria-hidden>
              ▸
            </span>
            {activeTasks.length > 0 && (
              <span className="dot dot-live" aria-hidden />
            )}
            <span className="op-strip-label">Subagents</span>
            <span
              className={
                "child-head-count mono" +
                (activeTasks.length > 0 ? " child-head-count-live" : "")
              }
              data-child-head-count={String(activeTasks.length)}
              title={
                activeTasks.length === 1
                  ? "1 working sub-agent"
                  : `${activeTasks.length} working sub-agents`
              }
            >
              {activeTasks.length > 0
                ? `${activeTasks.length} live`
                : archivedTasks.length > 0
                  ? `${archivedTasks.length} done`
                  : "idle"}
            </span>
          </button>
          <div className="child-strip-head-actions">
            {isViewingChild && resolvedParentId && (
              <button
                type="button"
                className="btn-mini"
                data-main-stream-row
                title={
                  parentThreadTitle
                    ? `Back to Main: ${parentThreadTitle}`
                    : "Back to Main stream"
                }
                onClick={() => onOpenThread(resolvedParentId)}
              >
                ← Main
              </button>
             )}
          </div>
        </div>
      </aside>
    );
  }

  const railClass = [
    "subagents-rail",
    !hasStack ? "subagents-rail-popover" : "",
  ]
    .filter(Boolean)
    .join(" ");

  const renderTaskRow = (ct: ChildTask) => {
    const active = ct.state === "queued" || ct.state === "running";
    const failed = ct.state === "failed";
    const done = ct.state === "done";
    const canOpen = Boolean(ct.child_thread_id);
    const isCurrent = Boolean(
      ct.child_thread_id && ct.child_thread_id === activeThreadId,
    );
    const childTitle = ct.child_thread_id
      ? (childTitlesById?.[ct.child_thread_id] ?? "").trim()
      : "";
    const rowLabel = childTitle || ct.squad_role || ct.prompt;
    const durMs = taskDurationMs(ct, nowMs);
    const durText = durMs !== null ? formatElapsedDuration(durMs) : "";
    const modelLine = formatHarnessModel(ct);
    const nativeTooltip = [
      `${rowLabel}`,
      `Model: ${modelLine}`,
      ct.squad_role ? `Role: ${ct.squad_role}` : "",
      `State: ${ct.state}${durText ? ` (${durText})` : ""}`,
      failed && ct.result ? `Error: ${ct.result}` : "",
    ]
      .filter(Boolean)
      .join("\n");

    const openChild = (): void => {
      if (ct.child_thread_id) {
        onOpenThread(ct.child_thread_id);
      }
    };

    const showHover = (el: HTMLElement): void => {
      const rect = el.getBoundingClientRect();
      setHovered({
        taskId: ct.id,
        top: rect.top,
        left: rect.left,
        bottom: rect.bottom,
      });
    };

    const clearHover = (): void => {
      setHovered((cur) => (cur?.taskId === ct.id ? null : cur));
    };

    return (
      <div
        key={ct.id}
        className={
          "agent-row" +
          (isCurrent ? " agent-row-active" : "") +
          (canOpen ? " agent-row-clickable" : "") +
          (!active ? " agent-row-archived" : "")
        }
        data-child-task-row={ct.id}
        data-child-task-state={ct.state}
        data-open-child-task={canOpen ? ct.id : undefined}
        data-child-squad-role={ct.squad_role || undefined}
        role={canOpen ? "button" : undefined}
        tabIndex={canOpen ? 0 : undefined}
        title={nativeTooltip}
        onClick={canOpen ? openChild : undefined}
        onMouseEnter={(ev) => showHover(ev.currentTarget)}
        onMouseLeave={clearHover}
        onFocus={(ev) => showHover(ev.currentTarget)}
        onBlur={clearHover}
        onKeyDown={
          canOpen
            ? (ev) => {
                if (ev.key === "Enter" || ev.key === " ") {
                  ev.preventDefault();
                  openChild();
                }
              }
            : undefined
        }
      >
        <span
          className={
            "dot " +
            (active
              ? "dot-live"
              : done
                ? "dot-good"
                : failed
                  ? "dot-crit"
                  : "dot-idle")
          }
          aria-hidden
        />
        <span className="agent-row-name">{rowLabel}</span>
        <span className="agent-row-tail">
          {durText && (
            <span
              className={
                "agent-row-duration mono" +
                (active ? " agent-row-duration-live" : "")
              }
              data-child-duration={ct.id}
            >
              {durText}
            </span>
          )}
          {active ? (
            <button
              type="button"
              className="btn-xs btn-xs-crit"
              data-cancel-child-task={ct.id}
              disabled={stopping[ct.id] === true}
              onClick={(ev) => {
                ev.stopPropagation();
                void stop(ct.id);
              }}
            >
              {stopping[ct.id] ? "…" : "Stop"}
            </button>
          ) : failed ? (
            <span className="agent-row-state agent-row-state-crit">failed</span>
          ) : ct.state === "cancelled" ? (
            <span className="agent-row-state">stopped</span>
          ) : null}
        </span>
      </div>
    );
  };

  const hoveredTask = hovered
    ? (tasks.find((t) => t.id === hovered.taskId) ?? null)
    : null;
  let hoverCardStyle: CSSProperties | undefined;
  if (hovered && hoveredTask) {
    const vw = typeof window !== "undefined" ? window.innerWidth : 1280;
    const vh = typeof window !== "undefined" ? window.innerHeight : 800;
    const placeLeft = hovered.left >= 290;
    hoverCardStyle = placeLeft
      ? {
          top: Math.max(12, Math.min(hovered.top - 4, vh - 196)),
          right: Math.max(12, vw - hovered.left + 8),
        }
      : {
          top: Math.min(hovered.bottom + 6, vh - 196),
          right: 14,
        };
  }

  return (
    <aside
      className={railClass}
      data-child-tasks-bar
      data-subagents-collapsed="false"
    >
      <div className="child-strip-head">
        {hasStack ? (
          <button
            type="button"
            className="child-collapse-btn"
            data-child-tasks-collapse
            aria-expanded={true}
            title="Collapse sub-agents panel"
            onClick={() => {
              setDelegateOpen(false);
              manualToggle(true);
            }}
          >
            <span className="child-collapse-chev" aria-hidden>
              ▾
            </span>
            <span className="op-strip-label">Subagents</span>
            <span
              className={
                "child-head-count mono" +
                (activeTasks.length > 0 ? " child-head-count-live" : "")
              }
              data-child-head-count={String(activeTasks.length)}
              title={
                activeTasks.length === 1
                  ? "1 working sub-agent"
                  : `${activeTasks.length} working sub-agents`
              }
            >
              {activeTasks.length > 0
                ? `${activeTasks.length} live`
                : archivedTasks.length > 0
                  ? `${archivedTasks.length} done`
                  : "idle"}
            </span>
          </button>
        ) : (
          <span className="op-strip-label">Subagents</span>
        )}
        <div className="child-strip-head-actions">
          {canDelegate && (
            <button
              type="button"
              className="btn-mini"
              data-delegate-toggle
              aria-expanded={delegateOpen}
              onClick={() => setDelegateOpen((o) => !o)}
            >
              {delegateOpen ? "Close" : "+ Delegate"}
            </button>
          )}
        </div>
      </div>
      {delegateOpen && canDelegate && (
        <form
          className="child-delegate-form"
          data-delegate-form
          onSubmit={(ev) => void submitDelegate(ev)}
        >
          <select
            className="input child-delegate-select"
            data-delegate-role-select
            value={roleId}
            disabled={delegating}
            onChange={(ev) => setRoleId(ev.target.value)}
          >
            <option value="">Default (inherit thread)</option>
            {dedupedRoles.map((r) => (
              <option key={r.id} value={r.id}>
                {`${r.name} (${r.id}${r.harness ? " · " + r.harness : ""}${r.model ? " · " + r.model : ""})`}
              </option>
            ))}
          </select>
          <input
            type="text"
            className="input child-delegate-prompt"
            data-delegate-prompt
            value={prompt}
            disabled={delegating}
            onChange={(ev) => setPrompt(ev.target.value)}
            placeholder="Delegate a task to a child worktree…"
          />
          <button
            type="submit"
            className="btn-mini child-delegate-submit"
            data-delegate-submit
            disabled={delegating || !prompt.trim()}
          >
            {delegating ? "Spawning…" : "Spawn"}
          </button>
        </form>
      )}
      {hasStack && (
        <div
          className="child-strip-list"
          data-child-tasks-list
          onScroll={() => setHovered(null)}
        >
          {resolvedParentId && (
            <button
              type="button"
              className={
                "agent-row agent-row-main" +
                (!isViewingChild ? " agent-row-active" : "")
              }
              data-main-stream-row
              title={
                parentThreadTitle
                  ? `Main stream: ${parentThreadTitle}`
                  : "Main stream"
              }
              onClick={() => onOpenThread(resolvedParentId)}
            >
              {isViewingChild && (
                <span className="agent-row-back" aria-hidden>
                  ←
                </span>
              )}
              <span
                className={"dot " + (parentRunning ? "dot-live" : "dot-idle")}
                aria-hidden
              />
              <span className="agent-row-name">Main</span>
              <span className="agent-row-tail">
                <span
                  className={
                    "agent-row-state" +
                    (parentRunning ? " agent-row-state-live" : "")
                  }
                >
                  {isViewingChild ? "back" : parentRunning ? "running" : "stream"}
                </span>
              </span>
            </button>
          )}
          {activeTasks.length > 0 && resolvedParentId && (
            <div className="agent-row-sep" aria-hidden />
          )}
          {activeTasks.map(renderTaskRow)}
          {activeTasks.length === 0 && archivedTasks.length > 0 && (
            <div className="child-strip-empty">No active sub-agents</div>
          )}
        </div>
      )}
      {hasStack && archivedTasks.length > 0 && (
        <div className="child-archive" data-child-archive>
          <button
            type="button"
            className="child-archive-toggle"
            data-child-archive-toggle
            aria-expanded={archiveOpen}
            onClick={() => {
              setHovered(null);
              setArchiveOpen((o) => !o);
            }}
          >
            <span className="child-collapse-chev" aria-hidden>
              {archiveOpen ? "▾" : "▸"}
            </span>
            <span className="child-archive-label">Archive</span>
            <span className="child-archive-count mono">
              {archivedTasks.length}
            </span>
            {failedArchivedCount > 0 && (
              <span className="child-archive-fail mono">
                {failedArchivedCount} failed
              </span>
            )}
          </button>
          {archiveOpen && (
            <div
              className="child-archive-list"
              data-child-archive-list
              onScroll={() => setHovered(null)}
            >
              {archivedTasks.map(renderTaskRow)}
            </div>
          )}
        </div>
      )}
      {hoveredTask && hoverCardStyle && (
        <div
          className="child-hover-card"
          data-child-hover-card={hoveredTask.id}
          role="tooltip"
          style={hoverCardStyle}
        >
          <div className="child-hover-head">
            <span
              className={
                "dot " +
                (hoveredTask.state === "queued" ||
                hoveredTask.state === "running"
                  ? "dot-live"
                  : hoveredTask.state === "done"
                    ? "dot-good"
                    : hoveredTask.state === "failed"
                      ? "dot-crit"
                      : "dot-idle")
              }
              aria-hidden
            />
            <span className="child-hover-state">{hoveredTask.state}</span>
            {(() => {
              const ms = taskDurationMs(hoveredTask, nowMs);
              return ms !== null ? (
                <span className="child-hover-dur mono">
                  {formatElapsedDuration(ms)}
                </span>
              ) : null;
            })()}
          </div>
          <div
            className="child-hover-model mono"
            data-child-hover-model={hoveredTask.model || ""}
            data-child-hover-harness={hoveredTask.harness_id || ""}
          >
            {formatHarnessModel(hoveredTask)}
          </div>
          {hoveredTask.squad_role && (
            <div
              className="child-hover-role"
              data-child-hover-role={hoveredTask.squad_role}
            >
              role: <span className="mono">{hoveredTask.squad_role}</span>
            </div>
          )}
          {(() => {
            const cTitle = hoveredTask.child_thread_id
              ? (childTitlesById?.[hoveredTask.child_thread_id] ?? "").trim()
              : "";
            const displayTitle = cTitle || hoveredTask.prompt;
            return displayTitle ? (
              <div className="child-hover-title">{displayTitle}</div>
            ) : null;
          })()}
          {hoveredTask.state === "failed" && hoveredTask.result && (
            <div className="child-hover-error">{hoveredTask.result}</div>
          )}
        </div>
      )}
    </aside>
  );
}

// --- P16: Durable Pending User Question Card --------------------------------

/**
 * Defense in depth: some legacy rows (older `GET /api/v1/tomtes/{id}`
 * payloads) ship raw `questions_json` with `questions` missing, which used
 * to crash QuestionCard with "questions is not iterable". Prefer the parsed
 * array; fall back to a safe JSON.parse of questions_json; never throw.
 */
export function normalizeQuestionItems(
  question: UserQuestion & { questions_json?: string | null },
): QuestionItem[] {
  if (Array.isArray(question.questions)) return question.questions;
  const raw = question.questions_json;
  if (typeof raw !== "string" || raw === "") return [];
  try {
    const parsed = JSON.parse(raw);
    return Array.isArray(parsed) ? (parsed as QuestionItem[]) : [];
  } catch {
    return [];
  }
}

export function QuestionCard({
  question,
  onRespond,
  onCancel,
  onError,
}: {
  question: UserQuestion;
  onRespond: (
    qId: string,
    answers: Record<string, string | string[]>,
  ) => Promise<void>;
  onCancel: (qId: string, reason?: string) => Promise<void>;
  onError: (message: string) => void;
}) {
  const [selected, setSelected] = useState<Record<string, string[]>>({});
  const [custom, setCustom] = useState<Record<string, string>>({});
  const [busy, setBusy] = useState(false);

  const toggleOption = (qId: string, label: string, multi: boolean): void => {
    setSelected((prev) => {
      const cur = prev[qId] ?? [];
      if (multi) {
        const next = cur.includes(label)
          ? cur.filter((x) => x !== label)
          : [...cur, label];
        return { ...prev, [qId]: next };
      }
      return { ...prev, [qId]: cur[0] === label ? [] : [label] };
    });
    if (!multi) {
      setCustom((prev) => (prev[qId] ? { ...prev, [qId]: "" } : prev));
    }
  };

  // Never assume question.questions is an array (legacy questions_json rows).
  const items = normalizeQuestionItems(question);

  const buildAnswers = (): Record<string, string | string[]> | null => {
    const out: Record<string, string | string[]> = {};
    for (const item of items) {
      const picks = selected[item.id] ?? [];
      const text = (custom[item.id] ?? "").trim();
      if (item.multiSelect) {
        const merged = text ? [...picks, text] : picks;
        if (merged.length === 0) return null;
        out[item.id] = merged;
      } else {
        const val = text || picks[0] || "";
        if (!val) return null;
        out[item.id] = val;
      }
    }
    return out;
  };

  const ready = buildAnswers() !== null;

  const handleSubmit = async (ev: React.FormEvent): Promise<void> => {
    ev.preventDefault();
    const answers = buildAnswers();
    if (!answers || busy) return;
    setBusy(true);
    try {
      await onRespond(question.id, answers);
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const handleCancel = async (): Promise<void> => {
    if (busy) return;
    setBusy(true);
    try {
      await onCancel(question.id, "skipped by operator");
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <form
      className="question-card"
      data-question-card={question.id}
      onSubmit={(ev) => void handleSubmit(ev)}
    >
      <div className="question-head">
        <span className="pill pill-stopping">question</span>
        <span className="question-title">
          {items.length === 1
            ? (items[0]?.header || "Agent needs your input")
            : `${items.length} questions for you`}
        </span>
        {question.expires_at && (
          <span className="meta question-exp">
            expires {shortTime(question.expires_at)}
          </span>
        )}
      </div>

      <div className="question-list">
        {items.map((item) => {
          const picks = selected[item.id] ?? [];
          const opts = item.options ?? [];
          const allowCustom = item.allowCustom !== false || opts.length === 0;
          return (
            <div
              key={item.id}
              className="question-item"
              data-question-item={item.id}
            >
              {items.length > 1 && item.header && (
                <div className="question-item-header">{item.header}</div>
              )}
              <div className="question-prompt">{item.question}</div>
              {opts.length > 0 && (
                <div
                  className="question-options"
                  role={item.multiSelect ? "group" : "radiogroup"}
                  aria-label={item.question}
                >
                  {opts.map((opt) => {
                    const isSel = picks.includes(opt.label);
                    return (
                      <button
                        key={opt.label}
                        type="button"
                        className={
                          "question-opt" + (isSel ? " selected" : "")
                        }
                        aria-pressed={isSel}
                        data-question-option={`${item.id}:${opt.label}`}
                        disabled={busy}
                        onClick={() =>
                          toggleOption(item.id, opt.label, !!item.multiSelect)
                        }
                      >
                        <span className="question-opt-label">{opt.label}</span>
                        {opt.description && (
                          <span className="question-opt-desc">
                            {opt.description}
                          </span>
                        )}
                      </button>
                    );
                  })}
                </div>
              )}
              {allowCustom && (
                <input
                  type="text"
                  className="input question-custom"
                  data-question-custom={item.id}
                  value={custom[item.id] ?? ""}
                  onChange={(ev) => {
                    const v = ev.target.value;
                    setCustom((prev) => ({ ...prev, [item.id]: v }));
                    if (!item.multiSelect && v.trim() !== "") {
                      setSelected((prev) =>
                        (prev[item.id]?.length ?? 0) > 0
                          ? { ...prev, [item.id]: [] }
                          : prev,
                      );
                    }
                  }}
                  placeholder={
                    opts.length > 0
                      ? "Or type a custom answer…"
                      : "Type your answer…"
                  }
                  disabled={busy}
                />
              )}
            </div>
          );
        })}
      </div>

      <div className="question-foot">
        <button
          type="submit"
          className="btn btn-warn"
          data-question-submit={question.id}
          disabled={busy || !ready}
        >
          {busy ? "Submitting…" : "Submit answers"}
        </button>
        <button
          type="button"
          className="btn btn-quiet"
          data-question-cancel={question.id}
          disabled={busy}
          onClick={() => void handleCancel()}
        >
          Skip / Cancel
        </button>
      </div>
    </form>
  );
}

// --- P16: Cross-Thread Provenance Strip -------------------------------------

export function ThreadSendsBar({
  sends,
  onOpenThread,
}: {
  sends: ThreadSendRecord[];
  onOpenThread: (senderThreadId: string) => void;
}) {
  const fromThreads = sends.filter(
    (s) => s.sender_thread_id && s.sender_thread_id !== "operator",
  );
  if (fromThreads.length === 0) return null;

  // Show unique senders (most recent send per sender first).
  const seen = new Set<string>();
  const unique: ThreadSendRecord[] = [];
  for (const rec of fromThreads) {
    if (seen.has(rec.sender_thread_id)) continue;
    seen.add(rec.sender_thread_id);
    unique.push(rec);
  }

  return (
    <div className="op-strip op-strip-sends" data-thread-sends-bar>
      <span className="op-strip-label">Provenance</span>
      <div className="sends-chip-list">
        {unique.map((rec) => {
          const title = rec.sender_title || rec.sender_thread_id;
          return (
            <button
              key={rec.id}
              type="button"
              className="send-chip"
              data-send-provenance={rec.sender_thread_id}
              title={
                rec.message_excerpt
                  ? `From ${title} (${shortTime(rec.created_at)}): ${rec.message_excerpt}`
                  : `Jump to sender thread ${title}`
              }
              onClick={() => onOpenThread(rec.sender_thread_id)}
            >
              <span className="dot dot-good" aria-hidden />
              <span>From thread · {title}</span>
            </button>
          );
        })}
      </div>
    </div>
  );
}

// --- Linked Companion Repositories Bar --------------------------------------

function projectBaseName(p: Project): string {
  if (p.name && p.name.trim() !== "") return p.name.trim();
  const clean = p.path.replace(/[\/]+$/, "");
  const idx = clean.lastIndexOf("/");
  return idx >= 0 ? clean.slice(idx + 1) : clean || p.id;
}

export function ThreadCompanionsBar({
  thread,
  project,
  allProjects,
  running,
  manageOpen,
  onCloseManage,
  onChanged,
  onError,
}: {
  thread: Thread;
  project: Project;
  allProjects: Project[];
  running: boolean;
  manageOpen: boolean;
  onCloseManage: () => void;
  onChanged: () => Promise<void>;
  onError: (msg: string) => void;
}) {
  const attached = thread.companions ?? [];
  const projectLinks = project.companions ?? [];
  const candidates = allProjects.filter(
    (p) => p.id !== project.id && !p.archived_at && p.is_git_repo,
  );
  const [selectedId, setSelectedId] = useState<string>("");
  const [access, setAccess] = useState<CompanionAccess>("rw");
  const [linkToProject, setLinkToProject] = useState<boolean>(true);
  const [busy, setBusy] = useState<string | null>(null);

  useEffect(() => {
    if (candidates.length > 0 && !candidates.some((c) => c.id === selectedId)) {
      const unattached = candidates.find(
        (c) => !attached.some((a) => a.companion_project_id === c.id),
      );
      setSelectedId((unattached ?? candidates[0]).id);
    }
  }, [candidates.length, attached.length, selectedId]);

  if (!manageOpen) {
    return null;
  }

  const handleAttach = async (ev: React.FormEvent): Promise<void> => {
    ev.preventDefault();
    if (!selectedId || busy !== null) return;
    setBusy("attach");
    try {
      if (linkToProject) {
        await api.linkProjectCompanion(project.id, selectedId, access);
      }
      await api.attachThreadCompanion(thread.id, selectedId, access);
      await onChanged();
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };

  const handleToggleAccess = async (
    companionProjectId: string,
    nextAccess: CompanionAccess,
  ): Promise<void> => {
    if (busy !== null) return;
    setBusy("toggle:" + companionProjectId);
    try {
      const isProjectLink = projectLinks.some(
        (pl) => pl.companion_project_id === companionProjectId,
      );
      if (isProjectLink) {
        await api.linkProjectCompanion(project.id, companionProjectId, nextAccess);
      }
      await api.attachThreadCompanion(thread.id, companionProjectId, nextAccess);
      await onChanged();
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };

  const handleDetach = async (companionProjectId: string): Promise<void> => {
    if (busy !== null || running) return;
    setBusy("detach:" + companionProjectId);
    try {
      await api.detachThreadCompanion(thread.id, companionProjectId);
      await onChanged();
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };

  const handleUnlinkProject = async (companionProjectId: string): Promise<void> => {
    if (busy !== null) return;
    setBusy("unlink:" + companionProjectId);
    try {
      await api.unlinkProjectCompanion(project.id, companionProjectId);
      await onChanged();
    } catch (e) {
      onError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };

  return (
    <div className="op-strip op-strip-companions" data-thread-companions-bar>
      {attached.length > 0 && (
        <div className="pr-chip-list">
          <span className="op-strip-label">Repos</span>
          {attached.map((c) => {
            const nextAccess: CompanionAccess = c.access === "rw" ? "ro" : "rw";
            return (
              <div
                key={c.companion_project_id}
                className="pr-chip"
                data-thread-companion={c.companion_project_id}
                title={`${c.name} (${c.access})\nWorktree: ${c.worktree_path}\nBranch: ${c.branch} (base: ${c.base_branch})`}
              >
                <span
                  className={
                    "dot " + (c.access === "rw" ? "dot-good" : "dot-idle")
                  }
                  aria-hidden
                />
                <span className="companion-chip-name mono">{c.name}</span>
                <button
                  type="button"
                  className="pill companion-chip-access"
                  data-companion-toggle-access={c.companion_project_id}
                  disabled={busy !== null}
                  title={`Click to switch ${c.name} to ${nextAccess === "rw" ? "read-write" : "read-only"}`}
                  onClick={() =>
                    void handleToggleAccess(c.companion_project_id, nextAccess)
                  }
                >
                  {c.access}
                </button>
                <button
                  type="button"
                  className="pr-chip-btn"
                  data-companion-detach={c.companion_project_id}
                  disabled={busy !== null || running}
                  title={
                    running
                      ? "Stop the running turn before detaching"
                      : `Detach ${c.name} worktree from this thread`
                  }
                  onClick={() => void handleDetach(c.companion_project_id)}
                >
                  ×
                </button>
              </div>
            );
          })}
        </div>
      )}

      {manageOpen && (
        <div className="companion-manage" data-companion-manage>
          <form className="companion-form" onSubmit={(e) => void handleAttach(e)}>
            <select
              className="select"
              data-companion-select
              value={selectedId}
              disabled={candidates.length === 0 || busy !== null}
              onChange={(e) => setSelectedId(e.target.value)}
            >
              {candidates.length === 0 ? (
                <option value="">No other git projects open</option>
              ) : (
                candidates.map((p) => (
                  <option key={p.id} value={p.id}>
                    {projectBaseName(p)}
                  </option>
                ))
              )}
            </select>
            <select
              className="select"
              data-companion-access
              value={access}
              disabled={busy !== null}
              onChange={(e) => setAccess(e.target.value as CompanionAccess)}
            >
              <option value="rw">read-write (rw)</option>
              <option value="ro">read-only (ro)</option>
            </select>
            <label className="companion-check">
              <input
                type="checkbox"
                data-companion-link-project
                checked={linkToProject}
                onChange={(e) => setLinkToProject(e.target.checked)}
              />
              <span>link to {projectBaseName(project)} (new threads)</span>
            </label>
            <button
              type="submit"
              className="btn btn-primary"
              data-companion-attach-submit
              disabled={!selectedId || busy !== null}
            >
              {busy === "attach" ? "Attaching…" : "Attach repo"}
            </button>
            <button
              type="button"
              className="btn btn-quiet"
              onClick={onCloseManage}
            >
              Done
            </button>
          </form>

          {projectLinks.length > 0 && (
            <div className="companion-proj-links" data-project-companion-links>
              <span className="meta">
                Project defaults on {projectBaseName(project)}:
              </span>
              {projectLinks.map((pl) => (
                <span key={pl.companion_project_id} className="companion-proj-pill">
                  <span className="mono">{pl.name || pl.companion_project_id}</span>
                  <span>({pl.access})</span>
                  <button
                    type="button"
                    className="pr-chip-btn"
                    data-project-companion-unlink={pl.companion_project_id}
                    disabled={busy !== null}
                    title={`Remove ${pl.name || pl.companion_project_id} from ${projectBaseName(project)} defaults`}
                    onClick={() => void handleUnlinkProject(pl.companion_project_id)}
                  >
                    ×
                  </button>
                </span>
              ))}
            </div>
          )}
        </div>
      )}
    </div>
  );
}
