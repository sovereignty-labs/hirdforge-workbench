import { describe, expect, it } from "vitest";
import {
  isSessionWorking,
  isThreadLive,
  isThreadWorking,
  threadSession,
  workingSession,
} from "./threadState";

type S = { id: string; status: string };
const running = (id: string): S => ({ id, status: "running" });
const ended = (id: string, status: string): S => ({ id, status });
const thread = (id: string, session: S | null) => ({ id, session });
const none = (): Record<string, { session: S | null; held: boolean }> => ({});
const liveOf = (
  entries: Record<string, { session: S | null; held?: boolean }>,
): Record<string, { session: S | null; held: boolean }> =>
  Object.fromEntries(
    Object.entries(entries).map(([k, v]) => [
      k,
      { session: v.session, held: v.held === true },
    ]),
  );

describe("isSessionWorking", () => {
  it("is false for no session", () => {
    expect(isSessionWorking(null)).toBe(false);
    expect(isSessionWorking(undefined)).toBe(false);
  });

  it("is false for every terminal status", () => {
    for (const status of ["finished", "error", "cancelled", "stopped"]) {
      expect(isSessionWorking({ status })).toBe(false);
    }
  });

  it("is true for anything still in flight", () => {
    for (const status of ["running", "stopping", "starting"]) {
      expect(isSessionWorking({ status })).toBe(true);
    }
  });
});

describe("threadSession", () => {
  it("prefers the stream's session over the snapshot's", () => {
    const t = thread("t1", running("snapshot"));
    expect(threadSession(liveOf({ t1: { session: running("stream") } }), t)?.id).toBe("stream");
  });

  it("falls back to the snapshot when the stream has none", () => {
    const t = thread("t1", running("snapshot"));
    expect(threadSession(liveOf({ t1: { session: null } }), t)?.id).toBe("snapshot");
    expect(threadSession(none(), t)?.id).toBe("snapshot");
  });

  it("is null when neither has one", () => {
    expect(threadSession(none(), thread("t1", null))).toBeNull();
  });
});

describe("working state", () => {
  it("a session that just ended is not working, from either source", () => {
    // The case the old call sites disagreed on: the object is still there,
    // its status is terminal.
    const fromStream = liveOf({ t1: { session: ended("s", "finished") } });
    expect(isThreadWorking(fromStream, thread("t1", null))).toBe(false);
    expect(workingSession(fromStream, thread("t1", null))).toBeNull();
    expect(isThreadWorking(none(), thread("t1", ended("s", "error")))).toBe(false);
  });

  it("a running session is working, and workingSession returns it", () => {
    const live = liveOf({ t1: { session: running("s") } });
    expect(isThreadWorking(live, thread("t1", null))).toBe(true);
    expect(workingSession(live, thread("t1", null))?.id).toBe("s");
    expect(isThreadWorking(none(), thread("t1", running("s")))).toBe(true);
  });

  it("counting working threads agrees with asking each one", () => {
    const threads = [
      thread("a", running("1")),
      thread("b", ended("2", "finished")),
      thread("c", null),
      thread("d", null),
    ];
    const live = liveOf({
      c: { session: running("3") },
      d: { session: ended("4", "cancelled") },
    });
    expect(threads.filter((t) => isThreadWorking(live, t)).map((t) => t.id)).toEqual(["a", "c"]);
  });
});

describe("isThreadLive", () => {
  it("is true for a working thread", () => {
    expect(isThreadLive(none(), thread("t1", running("s")))).toBe(true);
  });

  it("is true for an idle thread holding a step for the operator", () => {
    expect(isThreadLive(liveOf({ t1: { session: null, held: true } }), thread("t1", null))).toBe(true);
  });

  it("is false for an idle thread with nothing held", () => {
    expect(isThreadLive(liveOf({ t1: { session: ended("s", "finished") } }), thread("t1", null))).toBe(false);
    expect(isThreadLive(none(), thread("t1", null))).toBe(false);
  });
});
