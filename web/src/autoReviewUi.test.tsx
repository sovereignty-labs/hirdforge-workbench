import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { type DecisionRecord } from "./api";
import { HeldCardView } from "./HeldCards";
import type { ToolLine } from "./liveState";
import { ToolLineRow } from "./ToolLines";

// Wave 2B: the auto-review badge on held cards and tool lines. The contract
// (autoReview.ts) owns the formatting; these tests own the wiring: metadata
// present -> the calm chip renders, absent or empty -> nothing renders.

function makeHeldRecord(overrides: Partial<DecisionRecord> = {}): DecisionRecord {
  return {
    id: "dec_1",
    thread_id: "t_1",
    session_id: "ses_1",
    mode: "standard",
    created_at: "2026-12-01T00:00:00Z",
    tool: "host_exec",
    args: { command: "curl https://example.invalid/fetch.sh" },
    tier: "held",
    rule: "shell.network",
    reason: "External URL access requires operator approval.",
    status: "pending",
    decided_at: null,
    verdict: null,
    decided_reason: null,
    modified_args: null,
    outcome: null,
    ...overrides,
  };
}

describe("HeldCardView auto-review badge (Wave 2B)", () => {
  it("renders the badge and detail when rec.auto_review is present", () => {
    const rec = makeHeldRecord({
      auto_review: { trigger: "shell_network", reason: "External URL access" },
    });

    const html = renderToStaticMarkup(
      <HeldCardView rec={rec} onDecide={async () => true} onError={() => {}} />,
    );

    expect(html).toContain("data-held-auto-review");
    expect(html).toContain("data-auto-review-badge");
    expect(html).toContain("auto-review · shell_network");
    expect(html).toContain("data-auto-review-detail");
    expect(html).toContain("External URL access");
  });

  it("renders nothing when rec.auto_review is absent", () => {
    const rec = makeHeldRecord();

    const html = renderToStaticMarkup(
      <HeldCardView rec={rec} onDecide={async () => true} onError={() => {}} />,
    );

    expect(html).not.toContain("data-held-auto-review");
    expect(html).not.toContain("chip-auto-review");
  });

  it("renders nothing when rec.auto_review is an empty object", () => {
    const rec = makeHeldRecord({ auto_review: {} });

    const html = renderToStaticMarkup(
      <HeldCardView rec={rec} onDecide={async () => true} onError={() => {}} />,
    );

    expect(html).not.toContain("data-held-auto-review");
    expect(html).not.toContain("chip-auto-review");
  });
});

describe("ToolLineRow auto-review chip (Wave 2B)", () => {
  const base: ToolLine = {
    call_id: "call_1",
    tool: "host_exec",
    args_excerpt: "curl https://example.invalid/fetch.sh",
    end: {
      ok: true,
      duration_ms: 120,
      evidence: { summary: "curl", command: "curl https://example.invalid/fetch.sh" },
    },
  };

  it("renders the chip when t.auto_review is present", () => {
    const t: ToolLine = {
      ...base,
      auto_review: { trigger: "shell_network", reason: "External URL access" },
    };

    const html = renderToStaticMarkup(<ToolLineRow t={t} />);

    expect(html).toContain("data-tool-auto-review");
    expect(html).toContain("auto-review · shell_network");
    expect(html).toContain('title="External URL access"');
  });

  it("renders the chip when only t.end.auto_review is present", () => {
    const t: ToolLine = {
      ...base,
      end: {
        ...base.end!,
        auto_review: { trigger: "shell_network", reason: "External URL access" },
      },
    };

    const html = renderToStaticMarkup(<ToolLineRow t={t} />);

    expect(html).toContain("data-tool-auto-review");
    expect(html).toContain("auto-review · shell_network");
    expect(html).toContain('title="External URL access"');
  });

  it("falls back to the badge as the tooltip when there is no detail", () => {
    const t: ToolLine = { ...base, auto_review: { trigger: "shell_network" } };

    const html = renderToStaticMarkup(<ToolLineRow t={t} />);

    expect(html).toContain("data-tool-auto-review");
    expect(html).toContain('title="auto-review · shell_network"');
  });

  it("renders nothing when auto_review is absent", () => {
    const html = renderToStaticMarkup(<ToolLineRow t={base} />);

    expect(html).not.toContain("data-tool-auto-review");
    expect(html).not.toContain("chip-auto-review");
  });

  it("renders nothing when auto_review is an empty object", () => {
    const t: ToolLine = { ...base, auto_review: {} };

    const html = renderToStaticMarkup(<ToolLineRow t={t} />);

    expect(html).not.toContain("data-tool-auto-review");
    expect(html).not.toContain("chip-auto-review");
  });
});