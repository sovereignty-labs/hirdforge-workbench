import { describe, expect, it } from "vitest";
import { formatAutoReview, type AutoReviewMeta } from "./autoReview";

describe("formatAutoReview", () => {
  it("returns null for null and undefined", () => {
    expect(formatAutoReview(null)).toBeNull();
    expect(formatAutoReview(undefined)).toBeNull();
  });

  it("returns null for an empty object", () => {
    expect(formatAutoReview({})).toBeNull();
  });

  it("returns null for an object with only blank strings or null values", () => {
    expect(formatAutoReview({ reason: "", note: "   ", verdict: null })).toBeNull();
    expect(formatAutoReview({ trigger: "" })).toBeNull();
  });

  it("returns null for nested-empty or primitive-less objects", () => {
    expect(formatAutoReview({ inner: {}, blank: "  " })).toBeNull();
    expect(formatAutoReview({ nested: { inner: {} } })).toBeNull();
  });

  it("returns null for non-plain objects such as arrays", () => {
    expect(formatAutoReview(["trigger"] as unknown as AutoReviewMeta)).toBeNull();
  });

  it("builds badge, detail, and trigger from a trigger key and a detail key", () => {
    expect(
      formatAutoReview({ trigger: "shell_network", reason: "Command accesses external host" }),
    ).toEqual({
      badge: "auto-review \u00b7 shell_network",
      detail: "Command accesses external host",
      trigger: "shell_network",
    });
  });

  it("builds badge and detail from verdict and note", () => {
    expect(
      formatAutoReview({ verdict: "escalate", note: "Writes outside normal source tree" }),
    ).toEqual({
      badge: "auto-review \u00b7 escalate",
      detail: "Writes outside normal source tree",
      trigger: "escalate",
    });
  });

  it("builds badge and detail from escalation_trigger and summary", () => {
    expect(
      formatAutoReview({ escalation_trigger: "destructive_git", summary: "Force push requested" }),
    ).toEqual({
      badge: "auto-review \u00b7 destructive_git",
      detail: "Force push requested",
      trigger: "destructive_git",
    });
  });

  it("shows a plain badge when only a detail key is present", () => {
    expect(formatAutoReview({ reason: "Needs human review" })).toEqual({
      badge: "auto-review",
      detail: "Needs human review",
    });
  });

  it("checks trigger keys in declared order and picks the first non-empty string", () => {
    expect(formatAutoReview({ verdict: "a", trigger: "b" })).toEqual({
      badge: "auto-review \u00b7 b",
      detail: "verdict=a",
      trigger: "b",
    });
    expect(
      formatAutoReview({ escalation_trigger: "a", trigger: "", status: "b" }),
    ).toEqual({
      badge: "auto-review \u00b7 a",
      detail: "status=b",
      trigger: "a",
    });
    expect(formatAutoReview({ status: "s", action: "a" })).toEqual({
      badge: "auto-review \u00b7 a",
      detail: "status=s",
      trigger: "a",
    });
  });

  it("checks detail keys in declared order and picks the first non-empty string", () => {
    expect(formatAutoReview({ detail: "d", reason: "r" })).toEqual({
      badge: "auto-review",
      detail: "r",
    });
    expect(formatAutoReview({ message: "m", note: "", summary: "s" })).toEqual({
      badge: "auto-review",
      detail: "m",
    });
  });

  it("falls back to sorted primitive key=value pairs, excluding the trigger key", () => {
    expect(formatAutoReview({ escalated: true, score: 0.91 })).toEqual({
      badge: "auto-review",
      detail: "escalated=true \u00b7 score=0.91",
    });
    expect(formatAutoReview({ trigger: "t", b: 1, a: "x", c: false })).toEqual({
      badge: "auto-review \u00b7 t",
      detail: "a=x \u00b7 b=1 \u00b7 c=false",
      trigger: "t",
    });
  });

  it("treats zero and false as meaningful fallback values", () => {
    expect(formatAutoReview({ score: 0, flag: false })).toEqual({
      badge: "auto-review",
      detail: "flag=false \u00b7 score=0",
    });
  });

  it("collapses runs of whitespace and trims trigger and detail", () => {
    expect(
      formatAutoReview({ trigger: "  shell \t network ", reason: "  a    b  " }),
    ).toEqual({
      badge: "auto-review \u00b7 shell network",
      detail: "a b",
      trigger: "shell network",
    });
  });

  it("truncates a long trigger to 48 characters with an ellipsis", () => {
    const out = formatAutoReview({ trigger: "x".repeat(80), reason: "r" });
    expect(out?.trigger).toBe("x".repeat(47) + "\u2026");
    expect(out?.trigger?.length).toBe(48);
    expect(out?.badge).toBe("auto-review \u00b7 " + "x".repeat(47) + "\u2026");
  });

  it("truncates a long detail to 240 characters with an ellipsis", () => {
    const out = formatAutoReview({ reason: "y".repeat(300) });
    expect(out?.detail).toBe("y".repeat(239) + "\u2026");
    expect(out?.detail?.length).toBe(240);
  });

  it("caps the fallback primitive detail at 240 characters", () => {
    const out = formatAutoReview({ a: "w".repeat(300) });
    expect(out?.detail).toBe("a=" + "w".repeat(237) + "\u2026");
    expect(out?.detail?.length).toBe(240);
  });

  it("omits the trigger field when no trigger key matched", () => {
    const out = formatAutoReview({ reason: "Needs human review" });
    expect(out).not.toHaveProperty("trigger");
    const plain = formatAutoReview({ escalated: true });
    expect(plain).not.toHaveProperty("trigger");
  });
});
