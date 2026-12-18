import { describe, expect, it } from "vitest";
import { tomteMood } from "./tomteMood";

describe("tomteMood", () => {
  it("is asleep for a thread that has never run", () => {
    expect(tomteMood({ working: false, needsOperator: false })).toBe("asleep");
    expect(tomteMood({ working: false, needsOperator: false, lastTurn: null })).toBe("asleep");
  });

  it("is working while a turn is in flight", () => {
    expect(tomteMood({ working: true, needsOperator: false })).toBe("working");
  });

  it("needs you whenever something waits on the operator, even mid-turn", () => {
    expect(tomteMood({ working: true, needsOperator: true })).toBe("needs");
    expect(tomteMood({ working: false, needsOperator: true })).toBe("needs");
    expect(
      tomteMood({ working: false, needsOperator: true, lastTurn: { state: "error" } }),
    ).toBe("needs");
  });

  it("is done only after a turn that finished cleanly", () => {
    expect(
      tomteMood({ working: false, needsOperator: false, lastTurn: { state: "finished" } }),
    ).toBe("done");
    expect(
      tomteMood({
        working: false,
        needsOperator: false,
        lastTurn: { state: "finished", stopReason: "end_turn" },
      }),
    ).toBe("done");
  });

  it("is never drawn happy after a failure", () => {
    expect(
      tomteMood({ working: false, needsOperator: false, lastTurn: { state: "error" } }),
    ).toBe("unwell");
    // Finished without an error, but stopped at a limit: the work is not done.
    for (const stopReason of [
      "max_turns_reached",
      "repeated_tool_call",
      "tool_errors_exhausted",
      "no_actionable_output",
    ]) {
      expect(
        tomteMood({
          working: false,
          needsOperator: false,
          lastTurn: { state: "finished", stopReason },
        }),
      ).toBe("unwell");
    }
  });

  it("rests after a turn the operator cancelled", () => {
    expect(
      tomteMood({ working: false, needsOperator: false, lastTurn: { state: "cancelled" } }),
    ).toBe("asleep");
  });

  it("a new turn clears an old failure", () => {
    expect(
      tomteMood({ working: true, needsOperator: false, lastTurn: { state: "error" } }),
    ).toBe("working");
  });
});
