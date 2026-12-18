import { describe, expect, it } from "vitest";
import {
  TOMTE_PRESETS,
  autonomyLabel,
  describeSchedule,
  formatExecutionSummary,
  getTomtePreset,
  loopPresetLabel,
  normalizeScheduleTimes,
  normalizeTimesOfDay,
} from "./tomtePresets";

const VALID_AUTONOMY = new Set(["ask_first", "chores", "trusted"]);
const EMOJI_RE = /[\p{Extended_Pictographic}\uFE0F]/u;

describe("TOMTE_PRESETS", () => {
  it("exposes the 4 curated tomte presets", () => {
    expect(TOMTE_PRESETS).toHaveLength(4);
    expect(TOMTE_PRESETS.map((p) => p.id)).toEqual([
      "farmhand",
      "watchman",
      "gardener",
      "sweeper",
    ]);
  });

  it("matches the expected names, autonomy levels, and loop presets", () => {
    const byId = Object.fromEntries(TOMTE_PRESETS.map((p) => [p.id, p]));
    expect(byId.farmhand.label).toBe("Nisse — Morning Farmhand");
    expect(byId.farmhand.autonomy_level).toBe("chores");
    expect(byId.farmhand.loop_preset).toBe("verify-fix");

    expect(byId.watchman.label).toBe("Vard — Security & Policy Watch");
    expect(byId.watchman.autonomy_level).toBe("ask_first");
    expect(byId.watchman.loop_preset).toBe("audit");

    expect(byId.gardener.label).toBe("Tove — Docs & Decisions Gardener");
    expect(byId.gardener.autonomy_level).toBe("chores");
    expect(byId.gardener.loop_preset).toBe("implement-review-fix");

    expect(byId.sweeper.label).toBe("Birk — Release & Build Keeper");
    expect(byId.sweeper.autonomy_level).toBe("chores");
    expect(byId.sweeper.loop_preset).toBe("verify-fix");
  });

  it("enforces non-empty plain soul_md, valid autonomy levels, and zero emoji", () => {
    for (const preset of TOMTE_PRESETS) {
      expect(preset.name.trim().length).toBeGreaterThan(0);
      expect(preset.role.trim().length).toBeGreaterThan(0);
      expect(preset.description.trim().length).toBeGreaterThan(0);
      expect(VALID_AUTONOMY.has(preset.autonomy_level)).toBe(true);
      expect(preset.loop_preset.trim().length).toBeGreaterThan(0);
      expect(preset.soul_md.trim().length).toBeGreaterThan(100);

      for (const field of [
        preset.name,
        preset.label,
        preset.role,
        preset.description,
        preset.soul_md,
      ]) {
        expect(EMOJI_RE.test(field)).toBe(false);
      }

      // Grounded in evidence-first, gate-respecting tomte conventions
      expect(preset.soul_md.toLowerCase()).toMatch(/gate|hold/);
      expect(preset.soul_md.toLowerCase()).toMatch(/file:line|exit code/);
    }
  });

  it("looks up presets by id", () => {
    expect(getTomtePreset("farmhand")?.name).toBe("Nisse");
    expect(getTomtePreset("missing")).toBeUndefined();
  });
});

describe("plain-English helpers (P2 #15, #17)", () => {
  it("translates internal enum values to plain-English titles", () => {
    expect(autonomyLabel("ask_first")).toBe("Asks before acting");
    expect(autonomyLabel("chores")).toBe("Handles small chores autonomously");
    expect(autonomyLabel("trusted")).toBe("Runs with broad autonomy");
    expect(autonomyLabel("unknown")).toBe("Asks before acting");
    expect(loopPresetLabel("")).toBe("Single turn (no loop)");
    expect(loopPresetLabel("   ")).toBe("Single turn (no loop)");
    expect(loopPresetLabel("none")).toBe("Custom loop (none)");
    expect(loopPresetLabel("single")).toBe("Custom loop (single)");
    expect(loopPresetLabel("constructor")).toBe("Custom loop (constructor)");
    expect(loopPresetLabel("toString")).toBe("Custom loop (toString)");
    expect(loopPresetLabel("verify-fix")).toBe("Verify & fix");
    expect(loopPresetLabel("implement-review-fix")).toBe(
      "Build, review & fix",
    );
    expect(loopPresetLabel("audit")).toBe("Audit only");
    expect(loopPresetLabel("triage-prs")).toBe("Custom loop (triage-prs)");
    expect(loopPresetLabel("triage-prs")).not.toBe("Single turn (no loop)");
    expect(loopPresetLabel("  custom-round  ")).toBe(
      "Custom loop (custom-round)",
    );
  });

  it("describes schedules in one plain-English clause", () => {
    expect(describeSchedule("none")).toBe("Manual runs only");
    expect(describeSchedule("interval", { intervalMins: 45 })).toBe(
      "Runs every 45 minutes",
    );
    expect(describeSchedule("interval", { intervalMins: 240 })).toBe(
      "Runs every 4 hours",
    );
    expect(
      describeSchedule("fixed_time", {
        timesOfDay: ["06:00"],
        weekdays: [1, 2, 3, 4, 5],
      }),
    ).toBe("Runs Mon, Tue, Wed, Thu, Fri at 06:00");
    expect(
      describeSchedule("fixed_time", { timesOfDay: ["07:00", "18:30"] }),
    ).toBe("Runs every day at 07:00 and 18:30");
  });

  it("normalizes empty/whitespace time strings to 06:00 in describeSchedule and formatExecutionSummary", () => {
    expect(normalizeScheduleTimes([""])).toEqual(["06:00"]);
    expect(normalizeScheduleTimes(["   ", "", "invalid"])).toEqual(["06:00"]);
    expect(
      normalizeScheduleTimes(["", "  ", "18:30", "7:00", "07:00"]),
    ).toEqual(["07:00", "18:30"]);
    expect(
      normalizeTimesOfDay({ type: "fixed_time", times_of_day: [""] }),
    ).toEqual(["06:00"]);

    expect(describeSchedule("fixed_time", { timesOfDay: [""] })).toBe(
      "Runs every day at 06:00",
    );
    expect(
      describeSchedule("fixed_time", {
        timesOfDay: ["   ", ""],
        weekdays: [1, 3],
      }),
    ).toBe("Runs Mon, Wed at 06:00");
    expect(
      describeSchedule("fixed_time", {
        timesOfDay: ["", "18:30", "7:00", "07:00"],
      }),
    ).toBe("Runs every day at 07:00 and 18:30");

    expect(
      formatExecutionSummary({
        scheduleKind: "fixed_time",
        timesOfDay: ["", "   "],
        weekdays: [1, 3],
        projectCount: 1,
        autonomy: "chores",
      }),
    ).toBe(
      "Runs Mon, Wed at 06:00 · Selected projects · Handles small chores autonomously",
    );
  });

  it("composes the one-line execution summary for manual and scheduled configs", () => {
    expect(
      formatExecutionSummary({
        scheduleKind: "none",
        projectCount: 2,
        autonomy: "ask_first",
      }),
    ).toBe("Manual runs only · Selected projects · Asks before acting");
    expect(
      formatExecutionSummary({
        scheduleKind: "fixed_time",
        timesOfDay: ["06:00"],
        weekdays: [1, 2, 3, 4, 5],
        projectCount: 3,
        autonomy: "chores",
      }),
    ).toBe(
      "Runs Mon, Tue, Wed, Thu, Fri at 06:00 · Selected projects · Handles small chores autonomously",
    );
    expect(
      formatExecutionSummary({
        scheduleKind: "interval",
        intervalMins: 30,
        projectCount: 0,
        autonomy: "trusted",
      }),
    ).toBe("Runs every 30 minutes · No projects bound yet · Runs with broad autonomy");
  });

  it("keeps raw internal identifiers out of all preset display copy", () => {
    for (const preset of TOMTE_PRESETS) {
      for (const field of [
        preset.name,
        preset.label,
        preset.role,
        preset.description,
      ]) {
        expect(field).not.toContain("D57");
        expect(field).not.toContain("workbench-opsd");
        expect(field).not.toMatch(/\bask_first\b/);
        expect(field).not.toMatch(/\bverify-fix\b/);
        expect(field).not.toMatch(/\bimplement-review-fix\b/);
        expect(field).not.toContain("Soul Markdown");
      }
    }
  });
});
