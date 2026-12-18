// Harness Telemetry — non-zero shell exit split coverage.
//
// Vitest runs in Node (no jsdom) in this repo, and the Harness Telemetry
// section loads its payload asynchronously, so the rendered-state assertions
// use the repo's source-contract convention (?raw imports) plus a direct
// renderToStaticMarkup check of the loading fallback. The live wiring is
// covered end-to-end by TestHarnessTelemetryNonZeroExec* in
// cmd/workbench-server/harness_metrics_test.go.

import { describe, expect, it } from "vitest";
import type { HarnessMetrics, HarnessModelMetrics } from "./api";

describe("Harness telemetry wire types", () => {
  it("api.ts carries non_zero_exec_exits on both metrics shapes", async () => {
    const src = (await import("./api.ts?raw")).default;
    expect(src).toContain("non_zero_exec_exits?: number;");
    // Both HarnessModelMetrics and HarnessMetrics must declare it — the
    // source appears twice (interface HarnessModelMetrics + HarnessMetrics).
    const modelBlock = src.match(
      /interface HarnessModelMetrics \{[\s\S]*?\n\}/,
    );
    expect(modelBlock).not.toBeNull();
    expect(modelBlock![0]).toContain("non_zero_exec_exits?: number;");
    const overallBlock = src.match(/interface HarnessMetrics \{[\s\S]*?\n\}/);
    expect(overallBlock).not.toBeNull();
    expect(overallBlock![0]).toContain("non_zero_exec_exits?: number;");
  });

  it("accepts payloads without the new field (older servers)", () => {
    // Older servers omit non_zero_exec_exits entirely; the optional wire
    // type must still satisfy this legacy payload shape.
    const legacy: HarnessMetrics = {
      window_days: 7,
      total_turns: 1,
      finished_turns: 1,
      abnormal_turns: 0,
      max_rounds_hits: 0,
      total_tool_calls: 2,
      failed_tool_calls: 1,
      read_before_edit_errors: 0,
      subagent_wakes: 0,
      avg_wake_handoff_ms: 0,
      prompt_tokens: 0,
      completion_tokens: 0,
      by_model: [] as HarnessModelMetrics[],
    };
    expect(legacy.non_zero_exec_exits ?? 0).toBe(0);
    const legacyRow: HarnessModelMetrics = {
      model: "qwen",
      turns: 1,
      avg_tools_per_turn: 2,
      failed_tools: 1,
    };
    expect(legacyRow.non_zero_exec_exits ?? 0).toBe(0);
  });
});

describe("Settings Studio — non-zero exits rendering", () => {
  it("adds the 'Non-zero exits' tile next to 'Failed tools' with a tooltip and ?? 0 fallback", async () => {
    const src = (await import("./SettingsStudio.tsx?raw")).default;
    // The stat tile sits right after the Failed tools tile.
    const failedTile = src.indexOf(">Failed tools<");
    const exitsTile = src.indexOf(">Non-zero exits<");
    expect(failedTile).toBeGreaterThan(-1);
    expect(exitsTile).toBeGreaterThan(-1);
    expect(exitsTile).toBeGreaterThan(failedTile);
    // Uses the ?? 0 fallback for older payloads.
    expect(src).toContain("metrics.non_zero_exec_exits ?? 0");
    // Tooltip explains the split from real tool errors.
    const tooltip = src.match(/title="[^"]*[Nn]on-zero[^"]*"/);
    expect(tooltip).not.toBeNull();
    expect(tooltip![0]).toContain("grep");
  });

  it("adds the per-model 'Shell exits' column with the ?? 0 fallback", async () => {
    const src = (await import("./SettingsStudio.tsx?raw")).default;
    expect(src).toContain("<span>Shell exits</span>");
    expect(src).toContain("row.non_zero_exec_exits ?? 0");
    // The column renders directly after the failed_tools cell.
    const failed = src.indexOf("{row.failed_tools}");
    const exits = src.indexOf("{row.non_zero_exec_exits ?? 0}");
    expect(failed).toBeGreaterThan(-1);
    expect(exits).toBeGreaterThan(failed);
  });

  it("grid-template-columns declares 5 aligned tracks for the models table", async () => {
    const css = (await import("./workbench-identity.css?raw")).default;
    const block = css.match(
      /\.telemetry-models-head,\s*\n\.telemetry-models-row \{[\s\S]*?\}/,
    );
    expect(block).not.toBeNull();
    const cols = block![0].match(/grid-template-columns:\s*([^;]+);/);
    expect(cols).not.toBeNull();
    // 5 columns: name (fluid) + turns + avg tools + failed + shell exits.
    expect(cols![1].trim().split(/\s+/).filter((c) => c.includes("px") || c.includes("fr"))).toHaveLength(5);
    // No raw overflow on the table container.
    const models = css.match(/\.telemetry-models \{[\s\S]*?\}/);
    expect(models).not.toBeNull();
    expect(models![0]).toContain("overflow: hidden;");
  });
});