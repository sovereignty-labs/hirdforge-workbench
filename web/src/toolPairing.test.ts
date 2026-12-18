// Wave 2A (P1-10a): the canonical pairing helper's unit test. Pure Node —
// no jsdom, no node:fs (the CLAUDE.md gate).
import { describe, expect, it } from "vitest";
import { pairToolLines } from "./toolPairing";

describe("pairToolLines", () => {
  it("pairs tool_start/tool_end frames by call_id, in start order", () => {
    const lines = pairToolLines({
      tool_lines: [
        {
          kind: "tool_start",
          payload: { call_id: "c1", tool: "read", args_excerpt: "notes/a.md" },
        },
        {
          kind: "tool_start",
          payload: { call_id: "c2", tool: "write", args_excerpt: "notes/b.md" },
        },
        {
          kind: "tool_end",
          payload: {
            call_id: "c1",
            ok: true,
            duration_ms: 12,
            evidence: { summary: "read", path: "notes/a.md" },
          },
        },
      ],
    });
    expect(lines.map((l) => l.call_id)).toEqual(["c1", "c2"]);
    expect(lines[0].end).toMatchObject({ ok: true, duration_ms: 12 });
    expect(lines[1].end).toBeUndefined();
  });

  it("preserves auto_review from the start frame on the line", () => {
    const review = { verdict: "auto", reviewer: "opus", score: 0.9 };
    const lines = pairToolLines({
      tool_lines: [
        {
          kind: "tool_start",
          payload: { call_id: "c1", tool: "write", auto_review: review },
        },
        {
          kind: "tool_end",
          payload: {
            call_id: "c1",
            ok: true,
            duration_ms: 30,
            evidence: { summary: "write" },
          },
        },
      ],
    });
    expect(lines).toHaveLength(1);
    expect(lines[0].auto_review).toEqual(review);
  });

  it("preserves auto_review from the end frame on the line and its end", () => {
    const review = { verdict: "auto", reviewer: "opus", score: 0.9 };
    const lines = pairToolLines({
      tool_lines: [
        { kind: "tool_start", payload: { call_id: "c1", tool: "write" } },
        {
          kind: "tool_end",
          payload: {
            call_id: "c1",
            ok: true,
            duration_ms: 30,
            evidence: { summary: "write" },
            auto_review: review,
          },
        },
      ],
    });
    expect(lines).toHaveLength(1);
    expect(lines[0].auto_review).toEqual(review);
    expect(lines[0].end?.auto_review).toEqual(review);
  });

  it("takes auto_review from the end frame when the start carries none", () => {
    const review = { verdict: "flagged", note: "large diff" };
    const lines = pairToolLines({
      tool_lines: [
        { kind: "tool_start", payload: { call_id: "c1", tool: "write" } },
        {
          kind: "tool_end",
          payload: {
            call_id: "c1",
            ok: true,
            duration_ms: 5,
            auto_review: review,
          },
        },
      ],
    });
    expect(lines[0].auto_review).toEqual(review);
    expect(lines[0].end?.auto_review).toEqual(review);
  });

  it("ignores a non-object auto_review (arrays and scalars are not metadata)", () => {
    const lines = pairToolLines({
      tool_lines: [
        { kind: "tool_start", payload: { call_id: "c1", tool: "read", auto_review: [1] } },
        {
          kind: "tool_end",
          payload: { call_id: "c1", ok: true, duration_ms: 1, auto_review: "yes" },
        },
      ],
    });
    expect(lines[0].auto_review).toBeUndefined();
    expect(lines[0].end?.auto_review).toBeUndefined();
  });

  it("keeps decision_id linkage and sticks the unrouted flag", () => {
    const lines = pairToolLines({
      tool_lines: [
        {
          kind: "tool_start",
          payload: { call_id: "c1", tool: "exec", decision_id: "d_9" },
        },
        {
          kind: "tool_end",
          payload: { call_id: "c1", ok: true, duration_ms: 8, unrouted: true },
        },
      ],
    });
    expect(lines[0].decision_id).toBe("d_9");
    expect(lines[0].unrouted).toBe(true);
    expect(lines[0].end?.unrouted).toBe(true);
  });

  it("drops frames with no call_id and keeps an end-only line", () => {
    const lines = pairToolLines({
      tool_lines: [
        { kind: "tool_start", payload: { call_id: "", tool: "ghost" } },
        {
          kind: "tool_end",
          payload: { call_id: "late", ok: false, duration_ms: 0 },
        },
      ],
    });
    expect(lines.map((l) => l.call_id)).toEqual(["late"]);
    expect(lines[0].end?.ok).toBe(false);
  });
});
