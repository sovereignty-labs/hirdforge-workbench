// Vitest unit tests for the Autonomous Log outcome-first shaping
// (extractLogHeadline + status/evidence chip deduplication). Pure Node, no DOM.

import { describe, expect, it } from "vitest";
import {
  dedupeJournalStatusChips,
  extractLogHeadline,
  isRoundPrompt,
  stripMarkdownLine,
} from "./tomteTalkFilter";

describe("isRoundPrompt", () => {
  it("recognizes the standard round trigger prompt with and without preset text", () => {
    expect(isRoundPrompt("Begin your round.")).toBe(true);
    expect(
      isRoundPrompt("Begin your round. Audit read-only: inspect projects."),
    ).toBe(true);
  });

  it("does not flag operator or outcome text", () => {
    expect(isRoundPrompt("Hey Chuck, status check?")).toBe(false);
    expect(isRoundPrompt("Patrol report: zero anomalies.")).toBe(false);
    expect(isRoundPrompt("")).toBe(false);
  });
});

describe("stripMarkdownLine", () => {
  it("strips inline markdown, bullets, and heading markers", () => {
    expect(stripMarkdownLine("**Patrol** complete — `build` is green.")).toBe(
      "Patrol complete — build is green.",
    );
    expect(stripMarkdownLine("# Heading\n- first bullet item")).toBe(
      "Heading first bullet item",
    );
  });

  it("strips label prefixes and strips links to their text", () => {
    expect(stripMarkdownLine("Outcome: all green.")).toBe("all green.");
    expect(
      stripMarkdownLine("See [the diff](https://git.example.com/pr/1) now."),
    ).toBe("See the diff now.");
  });

  it("caps long lines at a word boundary with an ellipsis", () => {
    const out = stripMarkdownLine("word ".repeat(60).trim(), 100);
    expect(out.length).toBeLessThanOrEqual(101);
    expect(out.endsWith("…")).toBe(true);
    expect(out.endsWith("… ")).toBe(false);
  });
});

describe("extractLogHeadline", () => {
  it("promotes the first crisp outcome sentence", () => {
    expect(
      extractLogHeadline(
        "Patrol report: zero anomalies found.\n\nDetails:\n- build green\n- tests green",
      ),
    ).toBe("Patrol report: zero anomalies found.");
  });

  it("strips markdown syntax from the headline", () => {
    expect(
      extractLogHeadline("**Fixed** the `lint` failure in cmd/server.go."),
    ).toBe("Fixed the lint failure in cmd/server.go.");
  });

  it("returns null for empty, noise-only, or round-prompt outcomes", () => {
    expect(extractLogHeadline("")).toBeNull();
    expect(extractLogHeadline(null)).toBeNull();
    expect(extractLogHeadline("   ")).toBeNull();
    expect(
      extractLogHeadline(
        "Begin your round. Run the project's verification, triage failures, and report.",
      ),
    ).toBeNull();
  });

  it("returns null when the outcome restates the trigger prompt verbatim", () => {
    const prompt =
      "Begin your round. When the round is over, say what you did.";
    expect(extractLogHeadline(prompt, prompt)).toBeNull();
    expect(extractLogHeadline("Begin your round. Audit read-only.", prompt)).toBeNull();
  });

  it("still promotes a genuine outcome that merely begins after prompt context", () => {
    expect(
      extractLogHeadline(
        "Round complete — **all checks green**, no holds pending.",
        "Begin your round. Audit read-only.",
      ),
    ).toBe("Round complete — all checks green, no holds pending.");
  });

  it("sentence-cases a lowercase opening line", () => {
    expect(extractLogHeadline("all quiet on my watch")).toBe(
      "All quiet on my watch",
    );
  });

  it("falls back to the flattened line when no sentence terminator exists", () => {
    expect(extractLogHeadline("No anomalies found")).toBe(
      "No anomalies found",
    );
  });
});

describe("dedupeJournalStatusChips", () => {
  it("drops evidence chips that merely restate the status", () => {
    expect(dedupeJournalStatusChips("finished", "done")).toBeNull();
    expect(dedupeJournalStatusChips("done", "finished")).toBeNull();
    expect(dedupeJournalStatusChips("finished", "finished")).toBeNull();
    expect(dedupeJournalStatusChips("stopped", "stopping")).toBeNull();
  });

  it("keeps mechanical evidence chips that add information", () => {
    expect(dedupeJournalStatusChips("finished", "exit 3")).toBe("exit 3");
    expect(dedupeJournalStatusChips("finished", "loop #2/3")).toBe("loop #2/3");
    expect(dedupeJournalStatusChips("running", "paused")).toBe("paused");
    expect(dedupeJournalStatusChips("finished", "4 tools")).toBe("4 tools");
  });

  it("returns null for empty or missing evidence", () => {
    expect(dedupeJournalStatusChips("finished", "")).toBeNull();
    expect(dedupeJournalStatusChips("finished", null)).toBeNull();
    expect(dedupeJournalStatusChips("finished", undefined)).toBeNull();
  });
});