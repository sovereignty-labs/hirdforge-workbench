// Pure-Node unit tests for the PR inline-action state machine and the
// unified PR bar's actionability rule. No jsdom, no node:fs — the same
// environment the repo's Vitest suite runs in.

import { describe, expect, it } from "vitest";
import {
  armOrExecute,
  disarmPrAction,
  IDLE_PR_ACTION_STATE,
  isActionablePull,
  isDestructiveAction,
  prActionConfirmLabel,
  prActionPath,
  settlePrAction,
  type PrActionUiState,
} from "./prActions";

describe("prActionPath", () => {
  it("mirrors api.ts's pulls route prefix", () => {
    expect(prActionPath("t_1", "pr_2")).toBe(
      "/api/v1/threads/t_1/pulls/pr_2/action",
    );
  });

  it("URL-encodes both ids", () => {
    expect(prActionPath("a b", "c/d")).toBe(
      "/api/v1/threads/a%20b/pulls/c%2Fd/action",
    );
  });
});

describe("isDestructiveAction / prActionConfirmLabel", () => {
  it("approve is one click; merge/close/request_changes arm first", () => {
    expect(isDestructiveAction("approve")).toBe(false);
    expect(isDestructiveAction("merge")).toBe(true);
    expect(isDestructiveAction("close")).toBe(true);
    expect(isDestructiveAction("request_changes")).toBe(true);
  });

  it("labels match the two-click contract", () => {
    expect(prActionConfirmLabel("approve")).toBe("Approve");
    expect(prActionConfirmLabel("merge")).toBe("Confirm merge?");
    expect(prActionConfirmLabel("close")).toBe("Confirm close?");
    expect(prActionConfirmLabel("request_changes")).toBe(
      "Confirm request changes?",
    );
  });
});

describe("armOrExecute", () => {
  it("executes approve immediately without arming", () => {
    const r = armOrExecute(IDLE_PR_ACTION_STATE, "approve");
    expect(r.execute).toBe(true);
    expect(r.state.armed).toBeNull();
    expect(r.state.busy).toBe("approve");
  });

  it("arms a destructive action on the first click, executes on the second", () => {
    const armed = armOrExecute(IDLE_PR_ACTION_STATE, "merge");
    expect(armed.execute).toBe(false);
    expect(armed.state.armed).toBe("merge");
    expect(armed.state.busy).toBeNull();

    const fired = armOrExecute(armed.state, "merge");
    expect(fired.execute).toBe(true);
    expect(fired.state.armed).toBeNull();
    expect(fired.state.busy).toBe("merge");
  });

  it("re-arms another destructive action without executing", () => {
    const armed = armOrExecute(IDLE_PR_ACTION_STATE, "merge");
    const switched = armOrExecute(armed.state, "close");
    expect(switched.execute).toBe(false);
    expect(switched.state.armed).toBe("close");
  });

  it("never executes while busy", () => {
    const busy: PrActionUiState = { armed: null, busy: "merge", note: "" };
    const r = armOrExecute(busy, "approve");
    expect(r.execute).toBe(false);
    expect(r.state).toBe(busy);
  });

  it("request_changes arms first (the note input follows)", () => {
    const armed = armOrExecute(IDLE_PR_ACTION_STATE, "request_changes");
    expect(armed.execute).toBe(false);
    expect(armed.state.armed).toBe("request_changes");
  });
});

describe("disarmPrAction / settlePrAction", () => {
  it("disarm clears the armed action and note but keeps a busy submission", () => {
    const armed: PrActionUiState = { armed: "merge", busy: null, note: "x" };
    const d = disarmPrAction(armed);
    expect(d.armed).toBeNull();
    expect(d.note).toBe("");
    expect(d.busy).toBeNull();

    const busyArmed: PrActionUiState = { armed: "close", busy: "merge", note: "y" };
    const d2 = disarmPrAction(busyArmed);
    expect(d2.armed).toBeNull();
    expect(d2.busy).toBe("merge");
  });

  it("settle clears busy and armed, keeps the note", () => {
    const s = settlePrAction({ armed: "merge", busy: "merge", note: "n" });
    expect(s.armed).toBeNull();
    expect(s.busy).toBeNull();
    expect(s.note).toBe("n");
  });
});

describe("isActionablePull (unified chip rule)", () => {
  it("only an open, unmerged pull carries inline actions", () => {
    expect(isActionablePull({ pr_state: "open", merged: false })).toBe(true);
    expect(isActionablePull({ pr_state: "open", merged: true })).toBe(false);
    expect(isActionablePull({ pr_state: "closed", merged: false })).toBe(
      false,
    );
    expect(isActionablePull({ pr_state: "merged", merged: true })).toBe(false);
  });
});
