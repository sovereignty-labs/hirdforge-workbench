import type { ReactNode } from "react";
import type { MessageView } from "./api";
import type { ToolLine } from "./liveState";
import {
  dedupeJournalStatusChips,
  extractLogHeadline,
  isRoundPrompt,
} from "./tomteTalkFilter";
import type { TomteJournalEntry } from "./modesApi";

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

function journalStatusPillClass(entry: TomteJournalEntry): string {
  const s = entry.status.toLowerCase();
  if (
    s === "done" ||
    s === "completed" ||
    s === "finished" ||
    s === "ok" ||
    s === "passed" ||
    s === "escalated"
  ) {
    return "pill pill-live";
  }
  if (
    s === "needs_you" ||
    s === "held" ||
    s === "pending" ||
    s === "stopped" ||
    s === "cancelled"
  ) {
    return "pill pill-stopping";
  }
  if (s === "error" || s === "failed" || s === "exhausted" || s === "unwell") {
    return "pill pill-crit";
  }
  return "pill pill-muted";
}

function journalEvidenceClass(entry: TomteJournalEntry): string {
  if (entry.exit_code === 0) return "chip chip-ev";
  if (typeof entry.exit_code === "number" && entry.exit_code !== 0) {
    return "chip tomte-chip-crit";
  }
  const s = entry.status.toLowerCase();
  if (s === "done" || s === "completed" || s === "finished" || s === "ok") {
    return "chip chip-ev";
  }
  if (s === "error" || s === "failed" || s === "exhausted") {
    return "chip tomte-chip-crit";
  }
  return "chip";
}

// Autonomous Log tab: the journal of autonomous rounds. Each card is
// outcome-first — the round's first outcome line headlines the card while the
// repetitive trigger prompt demotes to a quiet collapsible — with deduplicated
// status chips, a tool count badge, and a collapsible transcript inspector.
export interface TomteLogTabProps {
  // Live round stream shown above the journal while a round runs off-operator.
  showLiveBlock: boolean;
  liveBlock: ReactNode;
  // Detail fetch state: the loading placeholder shows before the journal lands.
  detailLoading: boolean;
  hasDetail: boolean;
  journalEntries: TomteJournalEntry[];
  // Durable messages that belong to the autonomous log (non-operator turns).
  logMsgs: MessageView[];
  logMsgsByTurn: Map<string, MessageView[]>;
  // Per-turn tool lines for the tool count badge and transcript folds.
  toolsByTurn: Map<string, ToolLine[]>;
  renderTranscript: (messages: MessageView[]) => ReactNode;
  // Empty-state "Run Round" CTA state.
  runDisabled: boolean;
  onRunNow: () => void;
}

export function TomteLogTab({
  showLiveBlock,
  liveBlock,
  detailLoading,
  hasDetail,
  journalEntries,
  logMsgs,
  logMsgsByTurn,
  toolsByTurn,
  renderTranscript,
  runDisabled,
  onRunNow,
}: TomteLogTabProps) {
  return (
    <div className="tomte-tab-panel" data-tomte-panel="log">
      {showLiveBlock && liveBlock}
      {detailLoading && !hasDetail ? (
        <div className="tomte-empty-panel">Loading autonomous log…</div>
      ) : journalEntries.length === 0 && logMsgs.length === 0 && !showLiveBlock ? (
        <div className="tomte-empty-panel">
          <div className="tomte-empty-text" data-tomte-log-empty>
            No autonomous rounds yet — run a round or set a schedule to
            see activity here.
          </div>
          <button
            type="button"
            className="btn btn-primary btn-mini"
            data-tomte-log-run-cta
            disabled={runDisabled}
            onClick={onRunNow}
          >
            Run Round
          </button>
        </div>
      ) : (
        <div className="tomte-journal-list">
          {journalEntries.map((entry) => {
            const turnMsgs =
              entry.kind === "turn" ? (logMsgsByTurn.get(entry.id) ?? []) : [];
            // Outcome-first card: the journal title is the repetitive
            // round trigger prompt (or a bare kind label) for autonomous
            // turns — promote the round's first outcome line instead and
            // demote the prompt to a quiet collapsible secondary line.
            const isPromptTitle =
              isRoundPrompt(entry.title) || entry.title === "turn";
            const outcomeAssistant = turnMsgs.find(
              (m) => m.role === "assistant" && m.text.trim() !== "",
            );
            const headline = isPromptTitle
              ? extractLogHeadline(outcomeAssistant?.text ?? entry.summary)
              : null;
            const showPrompt =
              headline !== null &&
              isRoundPrompt(entry.title) &&
              entry.kind !== "loop";
            const toolCount =
              entry.kind === "turn" ? (toolsByTurn.get(entry.id) ?? []).length : 0;
            const evidenceChip = dedupeJournalStatusChips(
              entry.status,
              entry.evidence_chip,
            );
            return (
              <article
                key={entry.id}
                className="tomte-journal-entry"
                data-tomte-journal-entry={entry.id}
              >
                <div className="tomte-journal-head">
                  <span className="tomte-journal-kind">{entry.kind}</span>
                  <span className="tomte-journal-title">
                    {headline ?? entry.title}
                  </span>
                  <span
                    className={journalStatusPillClass(entry)}
                    data-tomte-journal-status
                  >
                    {entry.status}
                  </span>
                  {evidenceChip !== null && (
                    <span className={journalEvidenceClass(entry)}>
                      {evidenceChip}
                    </span>
                  )}
                  {toolCount > 0 && (
                    <span
                      className="chip"
                      title={`${toolCount} tool calls this round`}
                    >
                      {toolCount} tool{toolCount === 1 ? "" : "s"}
                    </span>
                  )}
                  <span className="grow" />
                  <span className="meta-item" title={entry.created_at}>
                    {shortTime(entry.created_at)}
                  </span>
                </div>
                {headline !== null && outcomeAssistant !== undefined && (
                  <div className="tomte-journal-summary">
                    {outcomeAssistant.text}
                  </div>
                )}
                {headline === null && entry.summary && (
                  <div className="tomte-journal-summary">
                    {entry.summary}
                  </div>
                )}
                {showPrompt && (
                  <details className="tomte-log-prompt">
                    <summary className="tomte-log-prompt-summary">
                      Trigger prompt
                    </summary>
                    <div className="tomte-log-prompt-text">{entry.title}</div>
                  </details>
                )}
                {turnMsgs.length > 0 && (
                  <details className="tomte-log-details">
                    <summary className="tomte-log-summary">
                      Inspect transcript ({turnMsgs.length} message
                      {turnMsgs.length === 1 ? "" : "s"})
                    </summary>
                    <div className="tomte-log-transcript">
                      {renderTranscript(turnMsgs)}
                    </div>
                  </details>
                )}
              </article>
            );
          })}
          {journalEntries.length === 0 && logMsgs.length > 0 && (
            <div className="tomte-journal-entry">
              <div className="tomte-log-transcript">
                {renderTranscript(logMsgs)}
              </div>
            </div>
          )}
        </div>
      )}
    </div>
  );
}