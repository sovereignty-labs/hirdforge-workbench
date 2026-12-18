/// <reference types="vite/client" />
import { describe, expect, it } from "vitest";
import { firstName, tomteHue, tomteIdentityVars } from "./tomteIdentity";

describe("tomteIdentity", () => {
  it("tomteHue is deterministic and stable across calls", () => {
    expect(tomteHue("tomte_1_abc")).toBe(tomteHue("tomte_1_abc"));
    expect(tomteHue("tomte_1_abc")).not.toBe(tomteHue("tomte_1_abd"));
  });

  it("tomteHue stays inside 0..359 for arbitrary ids", () => {
    for (const id of ["", "a", "Chuck", "tomte_9_zzz", "🎄", "x".repeat(500)]) {
      const h = tomteHue(id);
      expect(h).toBeGreaterThanOrEqual(0);
      expect(h).toBeLessThanOrEqual(359);
      expect(Number.isInteger(h)).toBe(true);
    }
  });

  it("identity vars carry an HSL hue angle custom property", () => {
    const vars = tomteIdentityVars("tomte_1_abc") as Record<string, string>;
    expect(vars["--tm-id-h"]).toBe(`${tomteHue("tomte_1_abc")}deg`);
  });

  it("firstName returns the first word of a name", () => {
    expect(firstName("Chuck Norse")).toBe("Chuck");
    expect(firstName("Val")).toBe("Val");
    expect(firstName("  Hagrid   the Great ")).toBe("Hagrid");
  });

  it("firstName never returns empty", () => {
    expect(firstName("")).toBe("Tomte");
    expect(firstName("   ")).toBe("Tomte");
  });
});