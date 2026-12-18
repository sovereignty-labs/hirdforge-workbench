import { describe, expect, it } from "vitest";
import {
  armOrExecute,
  disarmPrAction,
  IDLE_PR_ACTION_STATE,
  isDestructiveAction,
  prActionConfirmLabel,
  prActionPath,
  settlePrAction,
  type PrActionKind,
} from "./prActions";
import {
  partitionSteerSegments,
  partitionTurnMessages,
  snapshotSteerCheckpoint,
  turnHasMidTurnSteer,
} from "./composerUx";
import {
  resolveEnterAction,
  resolveRunningSendMode,
} from "./sendMode";

// ---------------------------------------------------------------- drafts ---

// The draft helpers must be pure-Node safe: with no localStorage defined
// every entry point no-ops instead of throwing.
describe("draftStorage (no localStorage in pure Node)", () => {
  it("loadDraft returns empty string without storage", async () => {
    const { loadDraft } = await import("./draftStorage");
    expect(loadDraft("project:t_1")).toBe("");
  });
  it("saveDraft and clearDraft no-op without storage", async () => {
    const { saveDraft, clearDraft } = await import("./draftStorage");
    expect(() => saveDraft("project:t_1", "half a thought")).not.toThrow();
    expect(() => clearDraft("project:t_1")).not.toThrow();
  });
  it("round-trips through an injected localStorage with the v1 prefix", async () => {
    const store = new Map<string, string>();
    const fake = {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => void store.set(k, v),
      removeItem: (k: string) => void store.delete(k),
      get length() {
        return store.size;
      },
    };
    (globalThis as { localStorage?: unknown }).localStorage = fake;
    try {
      const { loadDraft, saveDraft, clearDraft, DRAFT_KEY_PREFIX } = await import(
        "./draftStorage"
      );
      saveDraft("chat:c_9", "a draft that survives switching");
      expect(store.get(DRAFT_KEY_PREFIX + "chat:c_9")).toBe(
        "a draft that survives switching",
      );
      expect(loadDraft("chat:c_9")).toBe("a draft that survives switching");
      saveDraft("chat:c_9", "");
      expect(store.has(DRAFT_KEY_PREFIX + "chat:c_9")).toBe(false);
      expect(loadDraft("chat:c_9")).toBe("");
      saveDraft("chat:c_9", "x");
      clearDraft("chat:c_9");
      expect(store.has(DRAFT_KEY_PREFIX + "chat:c_9")).toBe(false);
    } finally {
      delete (globalThis as { localStorage?: unknown }).localStorage;
    }
  });
});

// ------------------------------------------------- Enter while running ----

describe("resolveEnterAction: Enter defaults to queue while running", () => {
  const base = { sendKey: "enter" as const };
  it("plain Enter while running queues (never steers)", () => {
    expect(resolveEnterAction({ ...base, running: true })).toEqual({
      kind: "queue",
    });
  });
  it("Alt+Enter while running steers", () => {
    expect(
      resolveEnterAction({ ...base, running: true, altKey: true }),
    ).toEqual({ kind: "steer" });
  });
  it("Ctrl+Enter and Cmd+Enter while running steer", () => {
    expect(
      resolveEnterAction({ ...base, running: true, ctrlKey: true }),
    ).toEqual({ kind: "steer" });
    expect(
      resolveEnterAction({ ...base, running: true, metaKey: true }),
    ).toEqual({ kind: "steer" });
  });
  it("Shift+Enter while running stays a newline", () => {
    expect(
      resolveEnterAction({ ...base, running: true, shiftKey: true }),
    ).toEqual({ kind: "none" });
  });
  it("idle plain Enter still sends", () => {
    expect(resolveEnterAction({ ...base, running: false })).toEqual({
      kind: "send",
    });
  });
  it("idle Shift+Enter is a newline", () => {
    expect(
      resolveEnterAction({ ...base, running: false, shiftKey: true }),
    ).toEqual({ kind: "none" });
  });
  it("idle honours the mod-enter send-key preference", () => {
    const pref = { sendKey: "mod-enter" as const, running: false };
    expect(resolveEnterAction(pref)).toEqual({ kind: "none" });
    expect(resolveEnterAction({ ...pref, ctrlKey: true })).toEqual({
      kind: "send",
    });
    expect(resolveEnterAction({ ...pref, metaKey: true })).toEqual({
      kind: "send",
    });
  });
  it("mod-enter preference still queues on plain Enter while running", () => {
    expect(
      resolveEnterAction({ sendKey: "mod-enter", running: true }),
    ).toEqual({ kind: "queue" });
  });
});

describe("resolveRunningSendMode", () => {
  it("the plain running action queues", () => {
    expect(resolveRunningSendMode(undefined)).toBe("queue");
    expect(resolveRunningSendMode("queue")).toBe("queue");
  });
  it("only an explicit steer intent steers", () => {
    expect(resolveRunningSendMode("steer")).toBe("steer");
  });
});

// ------------------------------------------------- steer segmentation -----

describe("snapshotSteerCheckpoint", () => {
  it("captures the pre-steer text, thought, and tool count", () => {
    const cp = snapshotSteerCheckpoint(
      { text: "before", thought: "hm", tools: [1, 2] },
      "2026-11-29T00:00:00Z",
    );
    expect(cp).toEqual({
      text: "before",
      thought: "hm",
      toolCount: 2,
      at: "2026-11-29T00:00:00Z",
    });
  });
});

describe("partitionSteerSegments (live stream)", () => {
  it("splits items at steer checkpoints, keeping pre-steer output above", () => {
    type Item = { kind: "text" | "steer"; body: string };
    const items: Item[] = [
      { kind: "text", body: "pre-1" },
      { kind: "text", body: "pre-2" },
      { kind: "steer", body: "do the thing" },
      { kind: "text", body: "post-1" },
    ];
    const segs = partitionSteerSegments(items, (i) => i.kind === "steer");
    expect(segs).toHaveLength(2);
    expect(segs[0]).toEqual({
      steered: false,
      items: [items[0], items[1]],
    });
    // The steer segment holds the bubble plus everything that streamed
    // after it — in order, so the bubble renders first and the post-steer
    // text below it.
    expect(segs[1]).toEqual({ steered: true, items: [items[2], items[3]] });
    // Ordering guarantee: every pre-steer item precedes the bubble, and the
    // bubble precedes the post-steer item.
    expect(items.indexOf(items[3])).toBeGreaterThan(items.indexOf(items[2]));
  });
  it("no steer means one unmarked segment holding everything", () => {
    const segs = partitionSteerSegments([1, 2, 3], () => false);
    expect(segs).toHaveLength(1);
    expect(segs[0].steered).toBe(false);
    expect(segs[0].items).toEqual([1, 2, 3]);
  });
});

describe("partitionTurnMessages (persisted turns)", () => {
  const msg = (
    id: string,
    role: "user" | "assistant",
    at: string,
  ): { id: string; role: "user" | "assistant"; created_at: string } => ({
    id,
    role,
    created_at: at,
  });
  it("renders assistant pre-steer, user steer, assistant post-steer in order", () => {
    const rows = partitionTurnMessages([
      msg("a2", "assistant", "2026-11-29T00:00:02Z"),
      msg("u1", "user", "2026-11-29T00:00:01Z"), // the steer landed mid-turn
      msg("a1", "assistant", "2026-11-29T00:00:00Z"),
      msg("u0", "user", "2026-11-28T23:59:59Z"), // the original prompt
    ]);
    expect(rows.map((r) => r.message.id)).toEqual(["u0", "a1", "u1", "a2"]);
    expect(rows.map((r) => r.kind)).toEqual([
      "user",
      "assistant",
      "user",
      "assistant",
    ]);
  });
  it("keeps a steer-less turn's order stable", () => {
    const rows = partitionTurnMessages([
      msg("u0", "user", "2026-11-28T23:59:59Z"),
      msg("a1", "assistant", "2026-11-29T00:00:00Z"),
      msg("a2", "assistant", "2026-11-29T00:00:01Z"),
    ]);
    expect(rows.map((r) => r.message.id)).toEqual(["u0", "a1", "a2"]);
  });
  it("tie-broken by original order when timestamps are equal", () => {
    const rows = partitionTurnMessages([
      msg("a1", "assistant", "2026-11-29T00:00:00Z"),
      msg("u1", "user", "2026-11-29T00:00:00Z"),
    ]);
    expect(rows.map((r) => r.message.id)).toEqual(["a1", "u1"]);
  });
  it("turnHasMidTurnSteer detects an interleaved steer", () => {
    expect(
      turnHasMidTurnSteer([
        msg("u0", "user", "2026-11-28T23:59:59Z"),
        msg("a1", "assistant", "2026-11-29T00:00:00Z"),
        msg("u1", "user", "2026-11-29T00:00:01Z"),
      ]),
    ).toBe(true);
    expect(
      turnHasMidTurnSteer([
        msg("u0", "user", "2026-11-28T23:59:59Z"),
        msg("a1", "assistant", "2026-11-29T00:00:00Z"),
      ]),
    ).toBe(false);
    expect(turnHasMidTurnSteer([])).toBe(false);
  });
});

// ---------------------------------------------------- PR action state -----

describe("prActionPath mirrors api.ts's pulls prefix", () => {
  it("builds the action endpoint under /api/v1/threads/{id}/pulls/{prId}", () => {
    expect(prActionPath("t_1", "pr_9")).toBe(
      "/api/v1/threads/t_1/pulls/pr_9/action",
    );
  });
  it("encodes both ids", () => {
    expect(prActionPath("t 1/x", "pr?2")).toBe(
      "/api/v1/threads/t%201%2Fx/pulls/pr%3F2/action",
    );
  });
});

describe("PR inline action confirm state machine", () => {
  const kinds: readonly PrActionKind[] = [
    "approve",
    "request_changes",
    "merge",
    "close",
  ];
  it("approve executes on the first click (no confirm)", () => {
    const r = armOrExecute(IDLE_PR_ACTION_STATE, "approve");
    expect(r.execute).toBe(true);
    expect(r.state.busy).toBe("approve");
    expect(r.state.armed).toBeNull();
  });
  it("merge/close/request_changes arm on the first click, execute on the second", () => {
    for (const kind of ["merge", "close", "request_changes"] as const) {
      expect(isDestructiveAction(kind)).toBe(true);
      const first = armOrExecute(IDLE_PR_ACTION_STATE, kind);
      expect(first.execute).toBe(false);
      expect(first.state.armed).toBe(kind);
      const second = armOrExecute(first.state, kind);
      expect(second.execute).toBe(true);
      expect(second.state.busy).toBe(kind);
      expect(second.state.armed).toBeNull();
    }
  });
  it("arming a different action re-arms to the new one", () => {
    const armed = armOrExecute(IDLE_PR_ACTION_STATE, "merge").state;
    const next = armOrExecute(armed, "close");
    expect(next.execute).toBe(false);
    expect(next.state.armed).toBe("close");
  });
  it("Esc/Cancel disarms without touching a busy submission", () => {
    const armed = armOrExecute(IDLE_PR_ACTION_STATE, "merge").state;
    expect(disarmPrAction(armed).armed).toBeNull();
    const busy = { armed: null, busy: "close" as const, note: "" };
    expect(disarmPrAction(busy).busy).toBe("close");
  });
  it("nothing executes while busy", () => {
    const busy = { armed: null, busy: "merge" as const, note: "" };
    expect(armOrExecute(busy, "approve").execute).toBe(false);
    expect(armOrExecute(busy, "close").execute).toBe(false);
  });
  it("settle clears the busy slot", () => {
    const busy = { armed: null, busy: "merge" as const, note: "" };
    expect(settlePrAction(busy)).toEqual({ armed: null, busy: null, note: "" });
  });
  it("confirm labels are operator-clear", () => {
    expect(prActionConfirmLabel("merge")).toBe("Confirm merge?");
    expect(prActionConfirmLabel("close")).toBe("Confirm close?");
    expect(prActionConfirmLabel("request_changes")).toContain("changes");
    expect(kinds).toContain("approve");
  });
});