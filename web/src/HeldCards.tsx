import { useEffect, useState } from "react";
import { type DecisionRecord } from "./api";
import { formatAutoReview } from "./autoReview";
import { relativeAge, toolFoldAfter, toolTarget } from "./heldShared";
import {
  ELEVATED_NOTICE_TEXT,
  formatElevatedTimeout,
  resolveElevatedRunAs,
  resolveElevatedTimeoutMs,
} from "./hostExecElevated";
import { Tomte } from "./TomteAvatar";

// The approval-queue entry (Task 3.3): the pending card carries the step
// detail (tool + args, the raw command in full for exec) and stays warm with
// the severity stripe while pending — operator-owned temperature, the house
// law. On decision it transitions to its recorded outcome (verdict +
// decided_at + the outcome evidence) and is never restyled as pending. The
// reject reason is required — it is shown to the model as the denial. The
// modify editor collects modified_args, a full replacement of args: what
// runs is exactly what is recorded (contract §4, §7).
export const HELD_DIFF_MAX_LINES_PER_SIDE = 30;
export const HELD_DIFF_MAX_HUNKS = 12;

export interface NormalizedEditHunk {
  oldStr: string;
  newStr: string;
  replaceAll?: boolean;
}

export interface NormalizedEditPayload {
  path: string | null;
  hunks: NormalizedEditHunk[];
}

function parseSingleEditHunk(entry: unknown): NormalizedEditHunk | null {
  if (entry === null || typeof entry !== "object" || Array.isArray(entry)) {
    return null;
  }
  const rec = entry as Record<string, unknown>;
  const oldStr =
    typeof rec.old_str === "string"
      ? rec.old_str
      : typeof rec.old_string === "string"
        ? rec.old_string
        : null;
  const newStr =
    typeof rec.new_str === "string"
      ? rec.new_str
      : typeof rec.new_string === "string"
        ? rec.new_string
        : null;
  if (oldStr === null || newStr === null) return null;
  return {
    oldStr,
    newStr,
    ...(rec.replace_all === true ? { replaceAll: true } : {}),
  };
}

/**
 * Normalizes `edit` tool payloads into a clean list of `{oldStr, newStr}`
 * hunks. Supports top-level `{old_str, new_str}` as well as batch `edits`
 * arrays (both native JS arrays and JSON-stringified arrays). Never throws on
 * malformed JSON; returns null so callers fall back safely to raw payload text.
 */
export function normalizeEditPayload(
  args: Record<string, unknown>,
  tool?: string,
): NormalizedEditPayload | null {
  const path =
    typeof args.path === "string" && args.path.trim() !== ""
      ? args.path.trim()
      : typeof args.file_path === "string" && args.file_path.trim() !== ""
        ? args.file_path.trim()
        : null;

  const isEditLikeTool =
    tool === undefined ||
    tool === "edit" ||
    tool === "multi_edit" ||
    tool === "str_replace";

  // 1. Top-level {old_str, new_str} (or old_string/new_string).
  const single = parseSingleEditHunk(args);
  if (single !== null && (path !== null || isEditLikeTool)) {
    return { path, hunks: [single] };
  }

  // 2. Batch `edits` array (native JS array or JSON-stringified array).
  if (!isEditLikeTool || args.edits === undefined || args.edits === null) {
    return null;
  }

  let rawEdits: unknown = args.edits;
  if (typeof rawEdits === "string") {
    try {
      rawEdits = JSON.parse(rawEdits);
    } catch {
      return null;
    }
  }
  if (!Array.isArray(rawEdits) || rawEdits.length === 0) {
    return null;
  }

  const hunks: NormalizedEditHunk[] = [];
  for (const item of rawEdits) {
    const hunk = parseSingleEditHunk(item);
    if (hunk === null) {
      // Never silently drop malformed entries in a batch edit; fall back to raw args.
      return null;
    }
    hunks.push(hunk);
  }
  return { path, hunks };
}

export function sliceDiffLines(
  text: string,
  maxLines = HELD_DIFF_MAX_LINES_PER_SIDE,
): { lines: string[]; omitted: number } {
  const all = text.split("\n");
  if (all.length <= maxLines) {
    return { lines: all, omitted: 0 };
  }
  return {
    lines: all.slice(0, maxLines),
    omitted: all.length - maxLines,
  };
}

/**
 * True when the server-generated hold reason simply repeats the edit tool +
 * target path already displayed in the approval card header (e.g.
 * `file edit: math.js` when the header already reads `edit math.js`).
 */
export function isRedundantEditReason(
  tool: string,
  target: string,
  reason: string,
): boolean {
  if (tool !== "edit") return false;
  const cleanTarget = target.trim().toLowerCase();
  const cleanReason = reason.trim().toLowerCase();
  if (cleanTarget === "" || cleanReason === "") return false;
  return (
    cleanReason === `file edit: ${cleanTarget}` ||
    cleanReason === `edit: ${cleanTarget}` ||
    cleanReason === cleanTarget
  );
}

// What the operator is being asked about, in the shape of the effect: an
// edit as the lines it removes and adds, a write as the file and its
// content, a command as the command. Anything else is the args as JSON.
export function StepDetail({
  tool,
  args,
  fallback,
  headerTarget,
  rule,
}: {
  tool?: string;
  args: Record<string, unknown>;
  fallback: string;
  headerTarget?: string;
  rule?: string;
}) {
  if (tool === "host_exec") {
    const cwd = typeof args.cwd === "string" && args.cwd.trim() !== "" ? args.cwd.trim() : null;
    const rawSecretEnv =
      (args.secretEnv && typeof args.secretEnv === "object" && !Array.isArray(args.secretEnv)
        ? (args.secretEnv as Record<string, unknown>)
        : args.secret_env && typeof args.secret_env === "object" && !Array.isArray(args.secret_env)
          ? (args.secret_env as Record<string, unknown>)
          : null);
    const secretEntries = rawSecretEnv
      ? Object.entries(rawSecretEnv)
          .filter(([, v]) => typeof v === "string" && v.trim() !== "")
          .sort(([a], [b]) => a.localeCompare(b))
      : [];
    const cmdText = typeof args.command === "string" ? args.command : fallback;
    if (args.elevated === true) {
      const runAs = resolveElevatedRunAs(args);
      const defaultCwd = runAs === "root" ? "/root" : "/home/user";
      const cwdLine = cwd !== null ? `cwd: ${cwd}` : `cwd: (default) ${defaultCwd}`;
      const identityLine =
        runAs === "root"
          ? "runs as root — uid 0"
          : "runs as kit — uid 1000 · groups kit, docker (docker is root-equivalent)";
      const timeoutLabel = formatElevatedTimeout(resolveElevatedTimeoutMs(args));
      return (
        <div className="held-step-wrap held-step-elevated-wrap" data-held-step>
          <pre
            className="held-step held-step-elevated mono"
            data-host-elevated-command
          >
            {cmdText}
          </pre>
          <div className="held-step-path mono held-elevated-cwd" data-host-exec-cwd>
            <span>{cwdLine}</span>
          </div>
          <div className="held-elevated-identity" data-host-elevated-identity>
            {identityLine}
          </div>
          {secretEntries.length > 0 && (
            <div className="held-host-secrets" data-host-exec-secrets>
              <span className="meta-item">env secrets</span>
              {secretEntries.map(([k, v]) => (
                <span key={k} className="chip mono held-secret-chip">
                  {k} &larr; {String(v)}
                </span>
              ))}
            </div>
          )}
          <div className="held-elevated-meta">
            <span className="chip mono held-elevated-timeout" data-host-elevated-timeout>
              timeout {timeoutLabel}
            </span>
          </div>
          <div className="held-elevated-notice" data-host-elevated-notice>
            {ELEVATED_NOTICE_TEXT}
          </div>
        </div>
      );
    }
    return (
      <div className="held-step-wrap" data-held-step>
        {cwd && (
          <div className="held-step-path mono" data-host-exec-cwd>
            <span className="meta-item">cwd</span>
            <span>{cwd}</span>
          </div>
        )}
        {secretEntries.length > 0 && (
          <div className="held-host-secrets" data-host-exec-secrets>
            <span className="meta-item">env secrets</span>
            {secretEntries.map(([k, v]) => (
              <span key={k} className="chip mono held-secret-chip">
                {k} &larr; {String(v)}
              </span>
            ))}
          </div>
        )}
        <pre className="held-step mono">{cmdText}</pre>
      </div>
    );
  }
  const editPayload = normalizeEditPayload(args, tool);
  if (editPayload !== null) {
    const visibleHunks = editPayload.hunks.slice(0, HELD_DIFF_MAX_HUNKS);
    const omittedHunks = Math.max(0, editPayload.hunks.length - visibleHunks.length);
    const showPathBar =
      (editPayload.path !== null && editPayload.path !== headerTarget) ||
      editPayload.hunks.length > 1;
    return (
      <div className="held-step-wrap" data-held-step>
        {showPathBar && (
          <div className="held-step-path mono">
            {editPayload.path !== null && editPayload.path !== headerTarget && (
              <span>{editPayload.path}</span>
            )}
            {editPayload.hunks.length > 1 && (
              <span className="meta-item" data-held-diff-count>
                {editPayload.hunks.length} edits
              </span>
            )}
          </div>
        )}
        <pre className="held-step held-diff mono" data-held-diff>
          {visibleHunks.map((hunk, hunkIdx) => {
            const oldSlice =
              hunk.oldStr !== ""
                ? sliceDiffLines(hunk.oldStr)
                : { lines: [], omitted: 0 };
            const newSlice =
              hunk.newStr !== ""
                ? sliceDiffLines(hunk.newStr)
                : { lines: [], omitted: 0 };
            const bothEmpty = hunk.oldStr === "" && hunk.newStr === "";
            return (
              <span key={hunkIdx} className="held-diff-hunk" data-held-diff-hunk={hunkIdx}>
                {editPayload.hunks.length > 1 ? (
                  <span
                    className={"held-diff-sep" + (hunkIdx === 0 ? " is-first" : "")}
                    data-held-diff-sep
                  >
                    {`Edit ${hunkIdx + 1} of ${editPayload.hunks.length}`}
                    {hunk.replaceAll && (
                      <>
                        {" "}
                        <span
                          className="held-diff-replace-all"
                          data-held-replace-all
                        >
                          replace all occurrences
                        </span>
                      </>
                    )}
                    {"\n"}
                  </span>
                ) : (
                  hunk.replaceAll && (
                    <span
                      className="held-diff-sep is-first"
                      data-held-diff-sep
                    >
                      <span
                        className="held-diff-replace-all"
                        data-held-replace-all
                      >
                        replace all occurrences
                      </span>
                      {"\n"}
                    </span>
                  )
                )}
                {bothEmpty && (
                  <span className="held-diff-more">{"(no line changes)\n"}</span>
                )}
                {oldSlice.lines.map((l, i) => (
                  <span key={`o${hunkIdx}-${i}`} className="diff-del">
                    {"- " + l + "\n"}
                  </span>
                ))}
                {oldSlice.omitted > 0 && (
                  <span className="held-diff-more" data-held-diff-more>
                    {`+${oldSlice.omitted} more lines\n`}
                  </span>
                )}
                {newSlice.lines.map((l, i) => (
                  <span key={`n${hunkIdx}-${i}`} className="diff-add">
                    {"+ " + l + "\n"}
                  </span>
                ))}
                {newSlice.omitted > 0 && (
                  <span className="held-diff-more" data-held-diff-more>
                    {`+${newSlice.omitted} more lines\n`}
                  </span>
                )}
              </span>
            );
          })}
          {omittedHunks > 0 && (
            <span className="held-diff-more" data-held-diff-more>
              {`+${omittedHunks} more ${omittedHunks === 1 ? "edit" : "edits"}\n`}
            </span>
          )}
        </pre>
        <details className="held-raw-args" data-held-raw-args>
          <summary
            className="held-raw-args-summary"
            title={rule ? `Policy rule: ${rule}` : undefined}
          >
            Show raw args
          </summary>
          {rule && (
            <div className="held-raw-rule mono" data-held-rule={rule}>
              policy rule: {rule}
            </div>
          )}
          <pre className="held-step held-raw-pre mono">{fallback}</pre>
        </details>
      </div>
    );
  }
  const path = typeof args.path === "string" ? args.path : null;
  if (path !== null && typeof args.content === "string") {
    return (
      <div className="held-step-wrap" data-held-step>
        <div className="held-step-path mono">
          {path}
          <span className="meta-item">
            {args.content.split("\n").length} lines
          </span>
        </div>
        <pre className="held-step mono">{args.content}</pre>
      </div>
    );
  }
  return (
    <pre className="held-step mono" data-held-step>
      {fallback}
    </pre>
  );
}

export function HeldCardView({
  rec,
  onDecide,
  onError,
}: {
  rec: DecisionRecord;
  onDecide: (
    decisionId: string,
    body: {
      verdict: "approve" | "reject" | "modify";
      reason?: string;
      modified_args?: Record<string, unknown>;
      grant?: string;
    },
  ) => Promise<boolean>;
  onError: (message: string) => void;
}) {
  const [form, setForm] = useState<"none" | "reject" | "modify">("none");
  const [reason, setReason] = useState("");
  const [argsText, setArgsText] = useState("");
  const [stepOpen, setStepOpen] = useState(false);
  // One decision in flight per card: a second click would post a second
  // verdict and earn a 409. The card stays busy after a success until the
  // record itself changes; a failure re-enables it with the form — and what
  // the operator typed — still in place.
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    setBusy(false);
  }, [rec.id, rec.status]);
  const decide = async (
    body: {
      verdict: "approve" | "reject" | "modify";
      reason?: string;
      modified_args?: Record<string, unknown>;
      grant?: string;
    },
    onSuccess?: () => void,
  ): Promise<void> => {
    if (busy) return;
    setBusy(true);
    const ok = await onDecide(rec.id, body);
    if (ok) {
      onSuccess?.();
    } else {
      setBusy(false);
    }
  };

  const pending = rec.status === "pending";
  const stepDetail =
    typeof rec.args.command === "string"
      ? (rec.args.command as string)
      : JSON.stringify(rec.args, null, 2);

  const submitModify = (): void => {
    let parsed: unknown;
    try {
      parsed = JSON.parse(argsText);
    } catch {
      onError("modified_args is not valid JSON");
      return;
    }
    if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) {
      onError(
        "modified_args must be a JSON object — a full replacement of the args",
      );
      return;
    }
    void decide(
      {
        verdict: "modify",
        modified_args: parsed as Record<string, unknown>,
      },
      () => setForm("none"),
    );
  };

  const target = toolTarget(JSON.stringify(rec.args));
  const isHostExec = rec.tool === "host_exec";
  const isElevatedHostExec = isHostExec && rec.args?.elevated === true;
  const elevatedRunAs = isElevatedHostExec ? resolveElevatedRunAs(rec.args) : null;
  const leaseOptions =
    pending && Array.isArray(rec.lease_options) && rec.lease_options.length > 0
      ? rec.lease_options
      : [];
  const hasLeaseOptions = leaseOptions.length > 0;
  const leaseScopeNote =
    hasLeaseOptions
      ? leaseOptions[0]?.description?.trim() ||
        "Isolated worktree only · auto-expires when turn ends"
      : null;
  const showReason =
    rec.reason.trim() !== "" && !isRedundantEditReason(rec.tool, target, rec.reason);
  // Auto-review metadata (Wave 2B): null renders nothing — absent or empty
  // auto_review never adds a line to the card.
  const autoReview = formatAutoReview(rec.auto_review);
  return (
    <div
      className={
        "held-card" +
        (isHostExec ? " held-card-host-exec" : "") +
        (isElevatedHostExec ? " held-card-host-elevated" : "") +
        (elevatedRunAs === "root" ? " held-card-host-elevated-root" : "") +
        (pending ? "" : " recorded " + rec.status)
      }
      data-held-card={rec.id}
      data-held-status={rec.status}
    >
      <div className="held-head">
        {pending ? (
          <>
            <Tomte mood="needs" size={46} />
            <span
              className="held-ask"
              data-held-pending
            >
              needs your approval
            </span>
          </>
        ) : (
          <span
            className={
              "pill " +
              (rec.status === "approved" || rec.status === "modified"
                ? "pill-live"
                : "pill-stopping")
            }
            data-held-verdict
          >
            {rec.status}
          </span>
        )}
        {isElevatedHostExec && elevatedRunAs !== null ? (
          <span
            className={
              "pill pill-host-elevated" +
              (elevatedRunAs === "root" ? " pill-host-elevated-root" : "")
            }
            data-host-exec-elevated={elevatedRunAs}
            title={
              elevatedRunAs === "root"
                ? "Elevated host execution via workbench-opsd as root (uid 0)"
                : "Elevated host execution via workbench-opsd as kit (uid 1000, docker)"
            }
          >
            {elevatedRunAs === "root" ? "HOST · ELEVATED (ROOT)" : "HOST · ELEVATED (KIT)"}
          </span>
        ) : (
          isHostExec && (
            <span
              className="pill pill-host-exec"
              data-host-exec-badge
              title="Runs on the Workbench host outside the Landlock worktree sandbox"
            >
              HOST · UNSANDBOXED
            </span>
          )
        )}
        <span className="held-what">
          <span className="tool-name">{rec.tool}</span>
          {target !== "" && <span className="tool-target mono">{target}</span>}
        </span>
        <span className="grow" />
        {rec.decided_at !== null && (
          <span className="meta-item" title={rec.decided_at}>
            {relativeAge(rec.decided_at) === "now" ? "just now" : `${relativeAge(rec.decided_at)} ago`}
          </span>
        )}
      </div>
      {showReason && (
        <div className="held-reason" data-held-reason>
          {rec.reason}
        </div>
      )}
      {autoReview !== null && (
        <div className="held-auto-review" data-held-auto-review>
          <span className="chip chip-auto-review mono" data-auto-review-badge>
            {autoReview.badge}
          </span>
          {autoReview.detail !== undefined && (
            <span className="held-auto-review-detail" data-auto-review-detail>
              {autoReview.detail}
            </span>
          )}
        </div>
      )}
      {(pending || stepDetail.length <= 160 || stepOpen) && (
        <StepDetail
          tool={rec.tool}
          args={rec.args}
          fallback={stepDetail}
          headerTarget={target}
          rule={rec.rule || undefined}
        />
      )}
      {!pending && stepDetail.length > 160 && (
        <button
          type="button"
          className="tool-more"
          data-held-step-toggle
          aria-expanded={stepOpen}
          onClick={() => setStepOpen((v) => !v)}
        >
          {stepOpen ? "hide details" : "show details"}
        </button>
      )}
      {pending &&
        (form === "none" ? (
          <div className="held-actions-wrap">
            <div className="btn-row held-actions" data-held-actions>
              <button
                className="btn btn-primary"
                data-approve-btn
                disabled={busy}
                onClick={() => void decide({ verdict: "approve" })}
              >
                {isElevatedHostExec
                  ? "approve → confirm on ops console"
                  : hasLeaseOptions
                    ? "Approve once"
                    : "approve"}
              </button>
              {leaseOptions.map((opt) => (
                <button
                  key={opt.scope}
                  type="button"
                  className="btn btn-lease"
                  data-approve-lease={opt.scope}
                  title={
                    opt.description ??
                    "Isolated worktree only · auto-expires when turn ends"
                  }
                  disabled={busy}
                  onClick={() =>
                    void decide({ verdict: "approve", grant: opt.scope })
                  }
                >
                  {opt.label}
                </button>
              ))}
              <button
                className="btn"
                data-modify-btn
                onClick={() => {
                  setArgsText(JSON.stringify(rec.args, null, 2));
                  setForm("modify");
                }}
              >
                {hasLeaseOptions ? "Modify…" : "modify"}
              </button>
              <button
                className="btn"
                data-reject-btn
                onClick={() => setForm("reject")}
              >
                {hasLeaseOptions ? "Reject" : "reject"}
              </button>
            </div>
            {leaseScopeNote && (
              <div className="held-lease-scope" data-held-lease-scope>
                {leaseScopeNote}
              </div>
            )}
          </div>
        ) : form === "reject" ? (
          <div className="held-form" data-reject-form>
            <div className="field">
              <label className="label" htmlFor={`reject-${rec.id}`}>
                reason — shown to the model as the denial
              </label>
              <input
                id={`reject-${rec.id}`}
                className="input"
                data-reject-reason
                value={reason}
                placeholder="why is this refused?"
                onChange={(ev) => setReason(ev.target.value)}
              />
            </div>
            <div className="btn-row">
              <button
                className="btn-ghost"
                onClick={() => {
                  setForm("none");
                  setReason("");
                }}
              >
                cancel
              </button>
              <button
                className="btn btn-stop"
                data-reject-confirm
                disabled={busy || reason.trim() === ""}
                onClick={() =>
                  void decide(
                    { verdict: "reject", reason: reason.trim() },
                    () => {
                      setForm("none");
                      setReason("");
                    },
                  )
                }
              >
                reject
              </button>
            </div>
          </div>
        ) : (
          <div className="held-form" data-modify-form>
            <div className="field">
              <label className="label" htmlFor={`args-${rec.id}`}>
                args — a full replacement; what runs is exactly what is
                recorded
              </label>
              <textarea
                id={`args-${rec.id}`}
                className="input mono"
                data-modify-args
                rows={4}
                value={argsText}
                onChange={(ev) => setArgsText(ev.target.value)}
              />
            </div>
            <div className="btn-row">
              <button
                className="btn-ghost"
                onClick={() => setForm("none")}
              >
                cancel
              </button>
              <button
                className="btn btn-primary"
                data-modify-confirm
                disabled={busy}
                onClick={submitModify}
              >
                run as edited
              </button>
            </div>
          </div>
        ))}
      {rec.status === "modified" && rec.modified_args !== null && (
        <pre className="held-step mono" data-modified-args>
          {typeof rec.modified_args.command === "string"
            ? (rec.modified_args.command as string)
            : JSON.stringify(rec.modified_args, null, 2)}
        </pre>
      )}
      {rec.status === "rejected" && (
        <div className="meta denied-text" data-denied-text>
          policy denied: {rec.decided_reason ?? ""}
        </div>
      )}
      {rec.status === "expired" && (
        <div className="meta denied-text" data-denied-text>
          policy denied: no decision in time
        </div>
      )}
      {rec.outcome !== null && (
        <div className="view-sub">
          <span
            className={
              "chip" +
              (rec.outcome.ran && rec.outcome.tool_ok ? " chip-ev" : "")
            }
            data-held-outcome
          >
            {rec.outcome.ran
              ? (rec.outcome.summary ??
                  (rec.outcome.tool_ok ? "ran ok" : "ran with error"))
              : (rec.outcome.tool_error ?? "not run")}
          </span>
        </div>
      )}
    </div>
  );
}

export function RecordedHeld({
  records,
  onDecide,
  onError,
}: {
  records: DecisionRecord[];
  onDecide: (
    decisionId: string,
    body: {
      verdict: "approve" | "reject" | "modify";
      reason?: string;
      modified_args?: Record<string, unknown>;
      grant?: string;
    },
  ) => Promise<boolean>;
  onError: (message: string) => void;
}) {
  const first = records[0]?.id ?? "";
  const [choice, setChoice] = useState<{ id: string; open: boolean } | null>(
    null,
  );
  if (records.length === 0) {
    return null;
  }
  const many = records.length > toolFoldAfter;
  const open = choice !== null && choice.id === first ? choice.open : !many;
  return (
    <div className="tool-fold" data-held-fold={open ? "open" : "closed"}>
      {!open && (
        <button
          type="button"
          className="tool-fold-btn"
          data-held-toggle
          aria-expanded={false}
          onClick={() => setChoice({ id: first, open: true })}
        >
          <span>show {records.length} decisions</span>
        </button>
      )}
      {open && many && (
        <button
          type="button"
          className="tool-fold-btn"
          data-held-toggle
          aria-expanded={true}
          onClick={() => setChoice({ id: first, open: false })}
        >
          hide decisions
        </button>
      )}
      {open &&
        records.map((rec) => (
          <HeldCardView
            key={rec.id}
            rec={rec}
            onDecide={onDecide}
            onError={onError}
          />
        ))}
    </div>
  );
}
