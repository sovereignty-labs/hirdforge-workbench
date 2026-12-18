import { describe, expect, it, vi } from "vitest";
import type { DecisionRecord } from "./api";
import type { WsEnvelope } from "./events";
import {
  EMPTY_LIVE_STATUS,
  EMPTY_TRANSCRIPT,
  isOlderSessionFrame,
  isStaleIdleReplayFrame,
  LiveStore,
} from "./liveStore";

function env(kind: string, payload: unknown, seq = 1): WsEnvelope {
  return {
    seq,
    ts: "2026-12-05T12:00:00Z",
    thread_id: "t1",
    session_id: "s1",
    kind,
    payload,
  };
}

describe("LiveStore subscriber isolation", () => {
  it("does not notify status listeners on text_delta, thought_delta, tool, or plan frames", () => {
    const store = new LiveStore();
    const statusListener = vi.fn();
    const threadAStatusListener = vi.fn();
    const transcriptAListener = vi.fn();
    const transcriptBListener = vi.fn();

    store.subscribeStatus(statusListener);
    store.subscribeThreadStatus("t1", threadAStatusListener);
    store.subscribeTranscript("t1", transcriptAListener);
    store.subscribeTranscript("t2", transcriptBListener);

    // Start a session on t1 — notifies status and t1 transcript, never t2 transcript.
    store.applyFrame(
      "t1",
      env("session_started", { session_id: "s1", model: "qwen4" }),
    );
    expect(statusListener).toHaveBeenCalledTimes(1);
    expect(threadAStatusListener).toHaveBeenCalledTimes(1);
    expect(transcriptAListener).toHaveBeenCalledTimes(1);
    expect(transcriptBListener).toHaveBeenCalledTimes(0);

    statusListener.mockClear();
    threadAStatusListener.mockClear();
    transcriptAListener.mockClear();

    // High-frequency streaming updates must NEVER notify status listeners or other threads.
    store.appendDeltas([
      ["t1", { text: "hello ", thought: "" }],
      ["t1", { text: "world", thought: "pondering" }],
    ]);
    store.applyFrame("t1", env("text_delta", { delta: "!" }));
    store.applyFrame("t1", env("thought_delta", { delta: "…" }));
    store.applyFrame(
      "t1",
      env("plan", { entries: [{ content: "step 1", status: "in_progress" }] }),
    );
    store.applyFrame(
      "t1",
      env("tool_start", {
        call_id: "c1",
        tool: "read_file",
        args_excerpt: "App.tsx",
      }),
    );
    store.applyFrame(
      "t1",
      env("tool_end", {
        call_id: "c1",
        ok: true,
        duration_ms: 12,
        evidence: {},
      }),
    );

    expect(statusListener).toHaveBeenCalledTimes(0);
    expect(threadAStatusListener).toHaveBeenCalledTimes(0);
    expect(transcriptBListener).toHaveBeenCalledTimes(0);
    expect(transcriptAListener).toHaveBeenCalledTimes(6);

    const tr = store.getTranscript("t1");
    expect(tr.text).toBe("hello world!");
    expect(tr.thought).toBe("pondering…");
    expect(tr.plan).toEqual([{ content: "step 1", status: "in_progress" }]);
    expect(tr.tools).toHaveLength(1);
    expect(tr.tools[0].end?.ok).toBe(true);
  });

  it("isolates streaming deltas on background thread t2 from active thread t1", () => {
    const store = new LiveStore();
    const statusListener = vi.fn();
    const transcriptT1 = vi.fn();
    const transcriptT2 = vi.fn();

    store.subscribeStatus(statusListener);
    store.subscribeTranscript("t1", transcriptT1);
    store.subscribeTranscript("t2", transcriptT2);

    store.appendDeltas([["t2", { text: "background output", thought: "" }]]);

    expect(statusListener).not.toHaveBeenCalled();
    expect(transcriptT1).not.toHaveBeenCalled();
    expect(transcriptT2).toHaveBeenCalledTimes(1);
    expect(store.getTranscript("t1")).toBe(EMPTY_TRANSCRIPT);
    expect(store.getTranscript("t2").text).toBe("background output");
  });

  it("keeps snapshots referentially stable when seedSessions/snapshot sees no change", () => {
    const store = new LiveStore();
    const statusListener = vi.fn();
    store.subscribeStatus(statusListener);

    store.seedSessions([
      {
        id: "t1",
        session: { id: "s1", status: "running", model: "qwen4", started_at: "2026-12-05T12:00:00Z" },
      },
    ]);
    expect(statusListener).toHaveBeenCalledTimes(1);
    const snap1 = store.getStatusMap();

    // Identical seed & snapshot should be no-ops.
    store.seedSessions([
      {
        id: "t1",
        session: { id: "s1", status: "running", model: "qwen4", started_at: "2026-12-05T12:00:00Z" },
      },
    ]);
    store.applyFrame(
      "t1",
      env("snapshot", {
        session: { id: "s1", status: "running", model: "qwen4" },
      }),
    );
    expect(statusListener).toHaveBeenCalledTimes(1);
    expect(store.getStatusMap()).toBe(snap1);
  });

  it("updates status and transcript on held decisions, reconnect, stop, and retire", () => {
    const store = new LiveStore();
    const statusListener = vi.fn();
    const transcriptListener = vi.fn();
    store.subscribeStatus(statusListener);
    store.subscribeTranscript("t1", transcriptListener);

    store.applyFrame("t1", env("session_started", { session_id: "s1", model: "m1" }));
    expect(store.getThreadStatus("t1").hasRun).toBe(true);
    expect(store.getSession("t1")?.id).toBe("s1");

    store.applyFrame("t1", env("held_step", { decision_id: "d1", tool: "host_exec" }));
    expect(store.isHeld("t1")).toBe(true);

    const pendingRec = {
      id: "d1",
      thread_id: "t1",
      session_id: "s1",
      tool: "host_exec",
      status: "pending",
    } as unknown as DecisionRecord;
    store.setHeldDecisions("t1", [pendingRec]);
    expect(store.getThreadStatus("t1").heldRecords).toHaveLength(1);
    expect(store.getTranscript("t1").held).toHaveLength(1);

    store.markReconnected("t1");
    expect(store.getThreadStatus("t1").reconnected).toBe(true);

    store.applyFrame(
      "t1",
      env("session_stopped", { session_id: "s1", reason: "finished" }),
    );
    expect(store.getThreadStatus("t1").session).toBeNull();
    expect(store.getThreadStatus("t1").stoppedSessionId).toBe("s1");
    expect(store.getTranscript("t1").stopped?.reason).toBe("finished");

    // Retiring clears hasRun, stoppedSessionId, and transcript.
    store.retireSession("t1", "s1");
    expect(store.getThreadStatus("t1").hasRun).toBe(false);
    expect(store.getThreadStatus("t1").stoppedSessionId).toBeNull();
    expect(store.getTranscript("t1").text).toBe("");
    expect(store.getTranscript("t1").model).toBe("m1");

    // Retiring an older session must not clobber a newly started or newly stopped session.
    store.applyFrame("t1", env("session_started", { session_id: "s2", model: "m2" }));
    expect(store.getThreadStatus("t1").reconnected).toBe(false);
    store.retireSession("t1", "s1");
    expect(store.getThreadStatus("t1").session?.id).toBe("s2");
    expect(store.getThreadStatus("t1").hasRun).toBe(true);

    store.applyFrame("t1", env("session_stopped", { session_id: "s2", reason: "finished" }));
    store.retireSession("t1", "s1");
    expect(store.getThreadStatus("t1").stoppedSessionId).toBe("s2");
    expect(store.getThreadStatus("t1").hasRun).toBe(true);

    store.clearThread("t1");
    expect(store.getThreadStatus("t1")).toBe(EMPTY_LIVE_STATUS);
    expect(store.getTranscript("t1")).toBe(EMPTY_TRANSCRIPT);
    expect(statusListener).toHaveBeenCalled();
    expect(transcriptListener).toHaveBeenCalled();
  });

  it("ignores stale replayed session_started/session_stopped/transcript frames from an older session after snapshot(S2)", () => {
    const store = new LiveStore();
    const statusListener = vi.fn();
    const transcriptListener = vi.fn();
    store.subscribeStatus(statusListener);
    store.subscribeTranscript("t1", transcriptListener);

    // Server sends snapshot for active follow-up session S2.
    store.applyFrame("t1", {
      seq: 10,
      ts: "2026-12-05T12:05:00Z",
      thread_id: "t1",
      session_id: "s_2_bbbb",
      kind: "snapshot",
      payload: {
        session: {
          id: "s_2_bbbb",
          status: "running",
          model: "qwen4",
          started_at: "2026-12-05T12:05:00Z",
        },
      },
    });
    expect(store.getSession("t1")?.id).toBe("s_2_bbbb");
    statusListener.mockClear();
    transcriptListener.mockClear();

    // Replay ring emits historical frames from finished Turn 1 session S1.
    store.applyFrame("t1", {
      seq: 1,
      ts: "2026-12-05T12:00:00Z",
      thread_id: "t1",
      session_id: "s_1_aaaa",
      kind: "session_started",
      payload: {
        session_id: "s_1_aaaa",
        model: "qwen4",
        started_at: "2026-12-05T12:00:00Z",
      },
    });
    store.applyFrame("t1", {
      seq: 2,
      ts: "2026-12-05T12:00:01Z",
      thread_id: "t1",
      session_id: "s_1_aaaa",
      kind: "text_delta",
      payload: { delta: "stale turn 1 text" },
    });
    store.applyFrame("t1", {
      seq: 3,
      ts: "2026-12-05T12:00:02Z",
      thread_id: "t1",
      session_id: "s_1_aaaa",
      kind: "tool_start",
      payload: { call_id: "c_old", tool: "read_file", args_excerpt: "old.ts" },
    });
    store.applyFrame("t1", {
      seq: 4,
      ts: "2026-12-05T12:00:03Z",
      thread_id: "t1",
      session_id: "s_1_aaaa",
      kind: "session_stopped",
      payload: { session_id: "s_1_aaaa", reason: "finished" },
    });

    // S2 must remain intact with zero spurious status/transcript notifications!
    expect(store.getSession("t1")?.id).toBe("s_2_bbbb");
    expect(store.getThreadStatus("t1").stoppedSessionId).toBeNull();
    expect(store.getThreadStatus("t1").stoppedReason).toBeNull();
    expect(store.getTranscript("t1").text).toBe("");
    expect(store.getTranscript("t1").tools).toHaveLength(0);
    expect(statusListener).not.toHaveBeenCalled();
    expect(transcriptListener).not.toHaveBeenCalled();

    // Direct helper coverage: numeric sequence prefix + ISO timestamp fallback.
    const curS2 = {
      id: "s_2_bbbb",
      status: "running",
      model: "qwen4",
      started_at: "2026-12-05T12:05:00Z",
    };
    expect(isOlderSessionFrame(curS2, "s_1_aaaa", "2026-12-05T12:06:00Z")).toBe(true);
    expect(isOlderSessionFrame(curS2, "s_3_cccc", "2026-12-05T12:04:00Z")).toBe(false);
    expect(isOlderSessionFrame(curS2, "s_2_bbbb", "2026-12-05T12:05:00Z")).toBe(false);
    expect(
      isOlderSessionFrame(
        { id: "custom-new", status: "running", model: "m", started_at: "2026-12-05T12:05:00Z" },
        "custom-old",
        "2026-12-05T12:01:00Z",
      ),
    ).toBe(true);
    expect(
      isOlderSessionFrame(
        { id: "custom-old", status: "running", model: "m", started_at: "2026-12-05T12:01:00Z" },
        "custom-new",
        "2026-12-05T12:05:00Z",
      ),
    ).toBe(false);
  });

  it("normalizes terminal sessions in seedSessions and snapshot, and clears stale sessions by ID", () => {
    const store = new LiveStore();

    // Terminal sessions seeded from REST never stick as live.
    store.seedSessions([
      {
        id: "t1",
        session: { id: "s_done", status: "finished", model: "m" },
      },
      {
        id: "t2",
        session: { id: "s_run", status: "running", model: "m" },
      },
    ]);
    expect(store.getSession("t1")).toBeNull();
    expect(store.getSession("t2")?.id).toBe("s_run");

    // A snapshot carrying a terminal status clears the running session.
    store.applyFrame("t2", {
      ts: "2026-12-10T00:00:00Z",
      thread_id: "t2",
      session_id: null,
      seq: 1,
      kind: "snapshot",
      payload: {
        thread: { id: "t2" },
        session: { id: "s_run", status: "stopped", model: "m" },
      },
    });
    expect(store.getSession("t2")).toBeNull();

    // clearSessionById reconciles a stale running session after Stop 409.
    store.seedSessions([
      { id: "t3", session: { id: "s_stale", status: "running", model: "m" } },
      { id: "t4", session: { id: "s_other", status: "running", model: "m" } },
    ]);
    const cleared = store.clearSessionById("s_stale");
    expect(cleared).toEqual(["t3"]);
    expect(store.getSession("t3")).toBeNull();
    expect(store.getSession("t4")?.id).toBe("s_other");
  });
});

describe("idle snapshot replay hardening", () => {
  it("isStaleIdleReplayFrame flags only non-snapshot frames at or below the idle snapshot seq", () => {
    expect(isStaleIdleReplayFrame(12, { kind: "session_started", seq: 1 })).toBe(true);
    expect(isStaleIdleReplayFrame(12, { kind: "session_stopped", seq: 12 })).toBe(true);
    expect(isStaleIdleReplayFrame(12, { kind: "session_started", seq: 13 })).toBe(false);
    // Snapshot frames themselves are never stale.
    expect(isStaleIdleReplayFrame(12, { kind: "snapshot", seq: 1 })).toBe(false);
    // No idle snapshot recorded: nothing is stale.
    expect(isStaleIdleReplayFrame(0, { kind: "session_started", seq: 1 })).toBe(false);
    // Guard against non-numeric seq.
    expect(
      isStaleIdleReplayFrame(12, { kind: "session_started", seq: undefined as unknown as number }),
    ).toBe(false);
  });

  it("ignores replayed frames after snapshot(seq=12, session=null) but honors a live session_started(seq=13)", () => {
    const store = new LiveStore();
    const statusListener = vi.fn();
    const transcriptListener = vi.fn();
    store.subscribeStatus(statusListener);
    store.subscribeTranscript("t1", transcriptListener);

    // Page reload: server sends an idle snapshot first...
    store.applyFrame("t1", {
      seq: 12,
      ts: "2026-12-05T12:00:10Z",
      thread_id: "t1",
      session_id: null,
      kind: "snapshot",
      payload: { session: null },
    });
    expect(store.getSession("t1")).toBeNull();
    statusListener.mockClear();
    transcriptListener.mockClear();

    // ...then replays the finished session's frames from the ring.
    store.applyFrame("t1", {
      seq: 1,
      ts: "2026-12-05T12:00:00Z",
      thread_id: "t1",
      session_id: "s_9_old",
      kind: "session_started",
      payload: { session_id: "s_9_old", model: "qwen4", started_at: "2026-12-05T12:00:00Z" },
    });
    store.applyFrame("t1", {
      seq: 6,
      ts: "2026-12-05T12:00:05Z",
      thread_id: "t1",
      session_id: "s_9_old",
      kind: "text_delta",
      payload: { delta: "already on disk" },
    });
    store.applyFrame("t1", {
      seq: 12,
      ts: "2026-12-05T12:00:09Z",
      thread_id: "t1",
      session_id: "s_9_old",
      kind: "session_stopped",
      payload: { session_id: "s_9_old", reason: "finished" },
    });

    // The idle thread stays idle: no phantom running session, no notifications.
    expect(store.getSession("t1")).toBeNull();
    expect(store.getThreadStatus("t1").hasRun).toBe(false);
    expect(store.getThreadStatus("t1").stoppedSessionId).toBeNull();
    expect(store.getTranscript("t1").text).toBe("");
    expect(statusListener).not.toHaveBeenCalled();
    expect(transcriptListener).not.toHaveBeenCalled();

    // A live session starting above the idle snapshot seq applies normally.
    store.applyFrame("t1", {
      seq: 13,
      ts: "2026-12-05T12:00:11Z",
      thread_id: "t1",
      session_id: "s_10_new",
      kind: "session_started",
      payload: { session_id: "s_10_new", model: "qwen4", started_at: "2026-12-05T12:00:11Z" },
    });
    expect(store.getSession("t1")?.id).toBe("s_10_new");
    expect(store.getThreadStatus("t1").hasRun).toBe(true);
    store.applyFrame("t1", {
      seq: 14,
      ts: "2026-12-05T12:00:12Z",
      thread_id: "t1",
      session_id: "s_10_new",
      kind: "text_delta",
      payload: { delta: "live output" },
    });
    expect(store.getTranscript("t1").text).toBe("live output");
  });

  it("replays a running session's frames identically when the snapshot carries a working session", () => {
    const store = new LiveStore();
    // Snapshot with a working session records no idle marker.
    store.applyFrame("t1", {
      seq: 5,
      ts: "2026-12-05T12:00:05Z",
      thread_id: "t1",
      session_id: "s_3_live",
      kind: "snapshot",
      payload: {
        session: {
          id: "s_3_live",
          status: "running",
          model: "qwen4",
          started_at: "2026-12-05T12:00:00Z",
        },
      },
    });
    // A mid-session reconnect replays frames from the same session below the
    // snapshot seq — they must apply exactly as before.
    store.applyFrame("t1", {
      seq: 4,
      ts: "2026-12-05T12:00:04Z",
      thread_id: "t1",
      session_id: "s_3_live",
      kind: "text_delta",
      payload: { delta: "replayed mid-session delta" },
    });
    expect(store.getTranscript("t1").text).toBe("replayed mid-session delta");
    expect(store.getSession("t1")?.id).toBe("s_3_live");
    expect(store.isStaleIdleReplay("t1", { kind: "text_delta", seq: 4 } as WsEnvelope)).toBe(false);
  });
});
