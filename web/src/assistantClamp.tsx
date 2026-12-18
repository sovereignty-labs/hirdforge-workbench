// Wave 2A: auto-clamp older assistant text walls. The LATEST assistant reply
// always stays fully expanded; older replies past a size threshold clamp to a
// calm max-height with a bottom fade and a toggle underneath — the same
// aesthetic as the user-message clamp (.msg-text-collapsed / .msg-user-toggle).
// Pure helper (shouldClampAssistantReply) + a reusable wrapper component
// (AssistantReplyText) so every transcript surface clamps identically.
import { memo, useState } from "react";
import { Markdown } from "./markdown";
import { ChevronIcon } from "./ui";

export const ASSISTANT_CLAMP_LINES = 18;
export const ASSISTANT_CLAMP_CHARS = 1200;

// Pure decision helper: a reply clamps when it is NOT the latest turn and it
// exceeds the threshold (>18 lines OR >1200 chars).
export function shouldClampAssistantReply(
  text: string,
  isLatestTurn = false,
): boolean {
  if (isLatestTurn) return false;
  const t = text ?? "";
  return (
    t.split("\n").length > ASSISTANT_CLAMP_LINES ||
    t.length > ASSISTANT_CLAMP_CHARS
  );
}

export function assistantReplyLineCount(text: string): number {
  return (text ?? "").split("\n").length;
}

export const AssistantReplyText = memo(function AssistantReplyText({
  text,
  isLatestTurn = false,
  className = "msg-assistant md",
}: {
  text: string;
  isLatestTurn?: boolean;
  className?: string;
}) {
  const lineCount = assistantReplyLineCount(text);
  const [expanded, setExpanded] = useState(false);
  const collapsible = shouldClampAssistantReply(text, isLatestTurn);

  if (!collapsible) {
    return (
      <div className={className} data-assistant-msg-text>
        <Markdown text={text} />
      </div>
    );
  }

  const collapsed = !expanded;
  return (
    <div
      className="msg-text-wrap"
      data-assistant-msg-collapsed={collapsed ? "true" : "false"}
    >
      <div
        className={className + (collapsed ? " msg-assistant-collapsed" : "")}
        data-assistant-msg-body
        onClick={() => {
          if (!collapsed) return;
          if (window.getSelection()?.toString()) return;
          setExpanded(true);
        }}
      >
        <Markdown text={text} />
      </div>
      <button
        type="button"
        className="msg-user-toggle"
        data-assistant-msg-toggle
        aria-expanded={expanded}
        onClick={() => setExpanded((v) => !v)}
      >
        <span className={"fold-chev" + (expanded ? " open" : "")} aria-hidden>
          <ChevronIcon />
        </span>
        <span>
          {expanded
            ? "Collapse reply"
            : `Show full reply (${lineCount.toLocaleString()} lines)`}
        </span>
      </button>
    </div>
  );
});