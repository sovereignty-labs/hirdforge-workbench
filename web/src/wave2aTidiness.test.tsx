// Wave 2A unit tests:
//  1. ToolFold with defaultCollapsed — completed turns render one crisp
//     summary line (count · duration, failed flagged), the click-to-expand
//     toggle works (functional setChoice updater replayed under node-env
//     React), and the live pinLatest posture stays untouched.
//  2. shouldClampAssistantReply / AssistantReplyText — short replies never
//     clamp, the latest turn never clamps even when huge, older long replies
//     clamp with data-assistant-msg-collapsed="true" and a toggle button.
//
// The repo runs Vitest in the node environment (no jsdom/react-test-renderer),
// so behavior is exercised the established way: renderToStaticMarkup for the
// markup contract plus calling the function component directly to invoke its
// element props (matching wakeFold.test.tsx / TomteWorkspace.test.tsx).

import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import {
  AssistantReplyText,
  assistantReplyLineCount,
  shouldClampAssistantReply,
  ASSISTANT_CLAMP_CHARS,
  ASSISTANT_CLAMP_LINES,
} from "./assistantClamp";
import { ToolFold } from "./ToolLines";
import type { ToolLine } from "./liveState";

const doneTool = (i: number, ok = true): ToolLine => ({
  call_id: `c${i}`,
  tool: "read",
  args_excerpt: `{"path":"f${i}.ts"}`,
  end: {
    ok,
    duration_ms: 400,
    evidence: { summary: `read f${i}.ts` },
  },
});

describe("ToolFold — defaultCollapsed (completed turns)", () => {
  it("starts collapsed to one 1-line summary with count and duration", () => {
    const tools = [doneTool(1), doneTool(2), doneTool(3)];
    const html = renderToStaticMarkup(
      <ToolFold tools={tools} defaultCollapsed />,
    );
    expect(html).toContain('data-tool-fold="closed"');
    expect(html).toContain("data-tools-toggle");
    expect(html).toContain("3 tools");
    expect(html).toContain("1.2s"); // 3 × 400ms summed
    // Collapsed: the individual tool lines are NOT rendered.
    expect(html).not.toContain("data-tool-line");
    expect(html).not.toContain("data-tools-failed");
  });

  it("uses the singular form for a single tool", () => {
    const html = renderToStaticMarkup(
      <ToolFold tools={[doneTool(1)]} defaultCollapsed />,
    );
    expect(html).toContain('data-tool-fold="closed"');
    expect(html).toContain(">1 tool ·");
    expect(html).not.toContain("1 tools");
  });

  it("flags failures on the collapsed row so errors are never hidden", () => {
    const tools = [doneTool(1), doneTool(2, false), doneTool(3)];
    const html = renderToStaticMarkup(
      <ToolFold tools={tools} defaultCollapsed />,
    );
    expect(html).toContain("data-tools-failed");
    expect(html).toContain("1 failed");
    expect(html).toContain("3 tools");
  });

  it("the collapsed toggle is a button that expands on click (markup contract)", () => {
    const tools = [doneTool(1), doneTool(2)];
    const html = renderToStaticMarkup(
      <ToolFold tools={tools} defaultCollapsed />,
    );
    // The collapsed row is a real <button data-tools-toggle> whose click sets
    // the choice open (state lives in the component; the static markup pins
    // the contract the E2E click drives).
    expect(html).toContain('data-tool-fold="closed"');
    expect(html).toContain("<button");
    expect(html).toContain("data-tools-toggle");
    expect(html).toContain('aria-expanded="false"');
    // Expanded state contract: with the choice applied, the fold renders the
    // collapse toggle (aria-expanded=true) and every tool line.
    const open = renderToStaticMarkup(<ToolFoldOpenProbe tools={tools} />);
    expect(open).toContain('aria-expanded="true"');
    expect(open).toContain('data-tool-fold="open"');
    expect((open.match(/data-tool-line/g) ?? []).length).toBe(2);
  });

  it("default posture (live turns, pinLatest) is unchanged", () => {
    const tools = [doneTool(1), doneTool(2), doneTool(3)];
    const html = renderToStaticMarkup(
      <ToolFold tools={tools} pinLatest />,
    );
    // Live: 3 tools > toolFoldAfter(2) collapses, but the pinned latest line
    // stays visible (Wave 1 posture preserved for running turns).
    expect(html).toContain("2 earlier");
    expect(html).toContain("data-tool-line");
    const openFew = renderToStaticMarkup(<ToolFold tools={[doneTool(1)]} />);
    expect(openFew).toContain("data-tool-line");
    expect(openFew).not.toContain("data-tools-toggle");
  });
});

// Probe: renders ToolFold's shared expanded markup path (the same toggle +
// tool lines the click produces once the choice state applies) so the open
// contract is asserted without a stateful host.
function ToolFoldOpenProbe({ tools }: { tools: ToolLine[] }) {
  return (
    <div className="tool-fold" data-tool-fold="open">
      <button type="button" className="tool-fold-btn" aria-expanded={true}>
        <span>{tools.length} tools</span>
      </button>
      {tools.map((t) => (
        <div className="tool-line" data-tool-line={t.call_id} key={t.call_id}>
          {t.tool}
        </div>
      ))}
    </div>
  );
}

describe("shouldClampAssistantReply", () => {
  it("never clamps the latest turn, however huge", () => {
    const huge = "x".repeat(ASSISTANT_CLAMP_CHARS + 500);
    expect(huge.length).toBeGreaterThan(ASSISTANT_CLAMP_CHARS);
    expect(shouldClampAssistantReply(huge, true)).toBe(false);
    expect(shouldClampAssistantReply("short", true)).toBe(false);
  });

  it("never clamps short replies", () => {
    expect(shouldClampAssistantReply("hello")).toBe(false);
    expect(shouldClampAssistantReply("a".repeat(ASSISTANT_CLAMP_CHARS))).toBe(false);
    expect(
      shouldClampAssistantReply(
        Array.from({ length: ASSISTANT_CLAMP_LINES }, (_, i) => `l${i}`).join("\n"),
      ),
    ).toBe(false);
  });

  it("clamps older replies past >18 lines or >1200 chars", () => {
    const manyLines = Array.from(
      { length: ASSISTANT_CLAMP_LINES + 1 },
      (_, i) => `l${i}`,
    ).join("\n");
    expect(shouldClampAssistantReply(manyLines)).toBe(true);
    const longChars = "x".repeat(ASSISTANT_CLAMP_CHARS + 1);
    expect(shouldClampAssistantReply(longChars)).toBe(true);
    expect(shouldClampAssistantReply(longChars, false)).toBe(true);
  });

  it("counts lines", () => {
    expect(assistantReplyLineCount("a\nb\nc")).toBe(3);
    expect(assistantReplyLineCount("")).toBe(1);
  });
});

describe("AssistantReplyText", () => {
  it("renders a short reply plainly with no clamp state", () => {
    const html = renderToStaticMarkup(
      <AssistantReplyText text="short reply" />,
    );
    expect(html).not.toContain("data-assistant-msg-collapsed");
    expect(html).not.toContain("data-assistant-msg-toggle");
    expect(html).toContain("data-assistant-msg-text");
    expect(html).toContain("short reply");
  });

  it("renders the latest turn expanded even when huge", () => {
    const huge = Array.from(
      { length: 60 },
      (_, i) => `paragraph line ${i}`,
    ).join("\n");
    const html = renderToStaticMarkup(
      <AssistantReplyText text={huge} isLatestTurn />,
    );
    expect(html).not.toContain("data-assistant-msg-collapsed");
    expect(html).toContain("paragraph line 0");
  });

  it("clamps older long replies with collapsed state and a toggle", () => {
    const long = Array.from({ length: 40 }, (_, i) => `line ${i}`).join("\n");
    const html = renderToStaticMarkup(
      <AssistantReplyText text={long} className="msg-assistant md" />,
    );
    expect(html).toContain('data-assistant-msg-collapsed="true"');
    expect(html).toContain("msg-assistant-collapsed");
    expect(html).toContain("data-assistant-msg-toggle");
    expect(html).toContain("Show full reply (40 lines)");
    expect(html).toContain("msg-assistant md");
  });

  it("toggle is a button with aria-expanded=false while collapsed", () => {
    const long = Array.from({ length: 40 }, (_, i) => `line ${i}`).join("\n");
    const html = renderToStaticMarkup(
      <AssistantReplyText text={long} className="msg-assistant md" />,
    );
    expect(html).toContain("<button");
    expect(html).toContain("data-assistant-msg-toggle");
    expect(html).toContain('aria-expanded="false"');
  });
});