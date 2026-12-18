import { memo } from "react";
import type { TurnReceipt as TurnReceiptData } from "./api";
import { formatDuration } from "./ui";

const MAX_INLINE_FILE_CHIPS = 6;

export function shouldShowTurnReceipt(
  receipt: TurnReceiptData | null | undefined,
): receipt is TurnReceiptData {
  if (!receipt) return false;
  return (
    receipt.total_files > 0 ||
    receipt.checks?.status !== "none" ||
    receipt.incomplete === true
  );
}

export function formatReceiptModelLabel(receipt: TurnReceiptData): string {
  const model = (receipt.model ?? "").trim();
  const ep = (receipt.endpoint_label ?? "").trim();
  if (ep && model) {
    if (model.toLowerCase().startsWith(ep.toLowerCase() + " ") || model.toLowerCase().startsWith(ep.toLowerCase() + "/")) {
      return model;
    }
    return `${ep} ${model}`;
  }
  return model || ep;
}

export function receiptFileShortName(filePath: string): string {
  const parts = filePath.split("/").filter(Boolean);
  if (parts.length <= 2) return filePath;
  return parts.slice(-2).join("/");
}

export interface TurnReceiptProps {
  receipt: TurnReceiptData;
  currentWorktreeHead?: string | null;
  /** True when the Worktree Review Drawer is already open for this thread. */
  reviewDrawerOpen?: boolean;
  onReviewChanges?: (filePath?: string) => void;
  onInspectToolCall?: (toolCallId: string) => void;
}

export const TurnReceipt = memo(function TurnReceipt({
  receipt,
  currentWorktreeHead,
  reviewDrawerOpen = false,
  onReviewChanges,
  onInspectToolCall,
}: TurnReceiptProps) {
  if (!shouldShowTurnReceipt(receipt)) {
    return null;
  }

  const files = Array.isArray(receipt.files) ? receipt.files : [];
  const visibleFiles = files.slice(0, MAX_INLINE_FILE_CHIPS);
  const overflowCount = Math.max(0, receipt.total_files - visibleFiles.length);
  const modelLabel = formatReceiptModelLabel(receipt);
  const isStale =
    Boolean(currentWorktreeHead) &&
    Boolean(receipt.worktree_head) &&
    currentWorktreeHead !== receipt.worktree_head;

  const checks = receipt.checks ?? { status: "none", summary: "No checks recorded" };
  const canInspectFailedCheck =
    checks.status === "failed" &&
    Boolean(checks.tool_call_id) &&
    typeof onInspectToolCall === "function";

  return (
    <section
      className="turn-receipt"
      aria-label="Turn receipt"
      data-turn-receipt
      data-receipt-attribution={receipt.attribution || "turn_delta"}
    >
      <div className="turn-receipt-top">
        {checks.status === "passed" ? (
          <span className="turn-receipt-check is-pass" data-receipt-checks="passed">
            <span aria-hidden="true">✓</span> {checks.summary || "Test command passed"}
          </span>
        ) : checks.status === "failed" ? (
          canInspectFailedCheck ? (
            <button
              type="button"
              className="turn-receipt-check is-fail is-clickable"
              data-receipt-checks="failed"
              data-receipt-failed-btn
              title="Open failed check output"
              onClick={() => onInspectToolCall!(checks.tool_call_id!)}
            >
              <span aria-hidden="true">✕</span> {checks.summary || "Checks failed"}
            </button>
          ) : (
            <span className="turn-receipt-check is-fail" data-receipt-checks="failed">
              <span aria-hidden="true">✕</span> {checks.summary || "Checks failed"}
            </span>
          )
        ) : (
          <span className="turn-receipt-check is-none" data-receipt-checks="none">
            {checks.summary || "No checks recorded"}
          </span>
        )}

        {receipt.total_files > 0 && (
          <>
            <span className="turn-receipt-sep" aria-hidden="true">·</span>
            <span className="turn-receipt-files-stat mono" data-receipt-diff-summary>
              {receipt.total_files} {receipt.total_files === 1 ? "file" : "files"}
              {receipt.incomplete ? (
                " (partial)"
              ) : (
                <>
                  {" ("}
                  <span className="turn-receipt-add">+{receipt.total_additions}</span>{" "}
                  <span className="turn-receipt-del">−{receipt.total_deletions}</span>
                  {")"}
                </>
              )}
            </span>
          </>
        )}
        {receipt.total_files === 0 && receipt.incomplete && (
          <>
            <span className="turn-receipt-sep" aria-hidden="true">·</span>
            <span className="turn-receipt-tag" data-receipt-incomplete>
              partial snapshot
            </span>
          </>
        )}

        {receipt.elapsed_ms > 0 && (
          <>
            <span className="turn-receipt-sep" aria-hidden="true">·</span>
            <span
              className="turn-receipt-elapsed mono"
              data-receipt-elapsed
              title="Total turn wall time"
            >
              {formatDuration(receipt.elapsed_ms)}
            </span>
          </>
        )}

        {modelLabel !== "" && (
          <>
            <span className="turn-receipt-sep" aria-hidden="true">·</span>
            <span
              className="turn-receipt-model mono"
              data-receipt-model
              title={modelLabel}
            >
              {modelLabel}
            </span>
          </>
        )}

        {receipt.attribution === "worktree_changes" && (
          <span
            className="turn-receipt-tag"
            data-receipt-worktree-changes
            title="Includes worktree changes that could not be isolated to a single turn"
          >
            worktree changes
          </span>
        )}

        {isStale && (
          <span className="turn-receipt-stale" data-receipt-stale>
            Worktree updated since receipt
          </span>
        )}
      </div>

      {(visibleFiles.length > 0 || onReviewChanges) && (
        <div className="turn-receipt-bottom">
          <div className="turn-receipt-chips" data-receipt-files>
            {visibleFiles.map((file) => (
              <button
                key={file.path}
                type="button"
                className="turn-receipt-chip mono"
                data-receipt-file={file.path}
                title={`Review ${file.path}`}
                onClick={() => onReviewChanges?.(file.path)}
              >
                <span className="turn-receipt-chip-name">
                  {receiptFileShortName(file.path)}
                </span>
                {file.additions > 0 && (
                  <span className="turn-receipt-add">+{file.additions}</span>
                )}
                {file.deletions > 0 && (
                  <span className="turn-receipt-del">−{file.deletions}</span>
                )}
              </button>
            ))}
            {overflowCount > 0 && (
              <button
                type="button"
                className="turn-receipt-chip turn-receipt-chip-more mono"
                data-receipt-more
                onClick={() => onReviewChanges?.()}
              >
                +{overflowCount} more
              </button>
            )}
          </div>

          {onReviewChanges && (
            <button
              type="button"
              className={
                reviewDrawerOpen
                  ? "btn btn-quiet turn-receipt-review is-viewing"
                  : "btn btn-primary turn-receipt-review"
              }
              data-receipt-review
              data-receipt-viewing={reviewDrawerOpen ? "true" : undefined}
              onClick={() => onReviewChanges()}
            >
              {reviewDrawerOpen ? "Viewing changes" : "Review changes →"}
            </button>
          )}
        </div>
      )}
    </section>
  );
});
