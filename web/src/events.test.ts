import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, clearDesktopTokenCache } from "./api";
import {
  isAlreadyTerminalStopError,
  MAX_LIVE_STREAMS,
  openThreadEvents,
  resetDesktopWsSessionBootstrapForTests,
  selectLiveStreamThreadIds,
} from "./events";

class FakeWebSocket {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSING = 2;
  static CLOSED = 3;
  static instances: FakeWebSocket[] = [];

  url: string;
  readyState = FakeWebSocket.CONNECTING;
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  constructor(url: string) {
    this.url = url;
    FakeWebSocket.instances.push(this);
  }

  emitOpen(): void {
    this.readyState = FakeWebSocket.OPEN;
    this.onopen?.(new Event("open"));
  }

  emitMessage(data: unknown): void {
    this.onmessage?.({ data: JSON.stringify(data) } as MessageEvent);
  }

  emitClose(): void {
    this.readyState = FakeWebSocket.CLOSED;
    this.onclose?.({} as CloseEvent);
  }

  close(): void {
    this.readyState = FakeWebSocket.CLOSED;
  }
}

describe("selectLiveStreamThreadIds", () => {
  it("always keeps selected, tiled, and live threads while capping below Chromium's 255-WS limit", () => {
    const projectThreads = Array.from({ length: 350 }, (_, i) => `t_${i + 1}_old`);
    const chosen = selectLiveStreamThreadIds({
      priorityIds: ["t_511_selected", "t_512_subagent"],
      liveIds: ["t_400_running"],
      selectedProjectIds: projectThreads,
    });

    expect(chosen.length).toBe(MAX_LIVE_STREAMS);
    expect(chosen.length).toBeLessThan(100);
    expect(chosen).toContain("t_511_selected");
    expect(chosen).toContain("t_512_subagent");
    expect(chosen).toContain("t_400_running");
    // Newest project threads (front of selectedProjectIds) fill remaining slots.
    expect(chosen).toContain("t_1_old");
    expect(chosen).not.toContain("t_350_old");
  });

  it("never drops priority or live threads even when they exceed maxStreams", () => {
    const chosen = selectLiveStreamThreadIds({
      priorityIds: ["p1", "p2", "p3"],
      liveIds: ["l1", "l2"],
      selectedProjectIds: ["idle1", "idle2"],
      maxStreams: 3,
    });
    expect(chosen).toEqual(["l1", "l2", "p1", "p2", "p3"]);
  });
});

describe("isAlreadyTerminalStopError", () => {
  it("matches 409 terminal/not-running conflicts from stopSession", () => {
    expect(
      isAlreadyTerminalStopError(
        new ApiError(
          "conflict",
          "session s_1747_36e6f3c9 is already terminal (status finished)",
        ),
      ),
    ).toBe(true);
    expect(
      isAlreadyTerminalStopError(
        new ApiError("conflict", "session s_1 is not running"),
      ),
    ).toBe(true);
    expect(
      isAlreadyTerminalStopError(
        new ApiError("conflict", "session s_1 already reached its terminal transition"),
      ),
    ).toBe(true);
  });

  it("ignores non-conflict or unrelated errors", () => {
    expect(
      isAlreadyTerminalStopError(
        new ApiError("unauthorized", "missing bearer token"),
      ),
    ).toBe(false);
    expect(
      isAlreadyTerminalStopError(
        new ApiError("conflict", "thread has a git operation in progress"),
      ),
    ).toBe(false);
    expect(isAlreadyTerminalStopError(new Error("network failed"))).toBe(false);
  });
});

describe("openThreadEvents", () => {
  const origWebSocket = globalThis.WebSocket;
  const origFetch = globalThis.fetch;
  const origLocation = globalThis.location;
  const origWindow = globalThis.window;
  const origDocument = globalThis.document;

  beforeEach(() => {
    vi.useFakeTimers();
    FakeWebSocket.instances = [];
    clearDesktopTokenCache();
    resetDesktopWsSessionBootstrapForTests();
    (globalThis as unknown as { WebSocket: unknown }).WebSocket = FakeWebSocket;
    (globalThis as unknown as { location: unknown }).location = {
      protocol: "https:",
      host: "workbench.example.test",
    };
  });

  afterEach(() => {
    vi.useRealTimers();
    (globalThis as unknown as { WebSocket: unknown }).WebSocket = origWebSocket;
    (globalThis as unknown as { fetch: unknown }).fetch = origFetch;
    (globalThis as unknown as { location: unknown }).location = origLocation;
    (globalThis as unknown as { window: unknown }).window = origWindow;
    (globalThis as unknown as { document: unknown }).document = origDocument;
    clearDesktopTokenCache();
    resetDesktopWsSessionBootstrapForTests();
  });

  it("reconnects immediately on online / visibilitychange without waiting out backoff", () => {
    const winListeners = new Map<string, Set<() => void>>();
    const docListeners = new Map<string, Set<() => void>>();
    const fakeDoc = {
      visibilityState: "hidden",
      addEventListener: (ev: string, fn: () => void) => {
        if (!docListeners.has(ev)) docListeners.set(ev, new Set());
        docListeners.get(ev)!.add(fn);
      },
      removeEventListener: (ev: string, fn: () => void) => {
        docListeners.get(ev)?.delete(fn);
      },
    };
    (globalThis as unknown as { window: unknown }).window = {
      addEventListener: (ev: string, fn: () => void) => {
        if (!winListeners.has(ev)) winListeners.set(ev, new Set());
        winListeners.get(ev)!.add(fn);
      },
      removeEventListener: (ev: string, fn: () => void) => {
        winListeners.get(ev)?.delete(fn);
      },
    };
    (globalThis as unknown as { document: unknown }).document = fakeDoc;

    const frames: unknown[] = [];
    const stream = openThreadEvents("t_1", { onFrame: (f) => frames.push(f) });
    expect(FakeWebSocket.instances).toHaveLength(1);
    expect(FakeWebSocket.instances[0].url).toBe(
      "wss://workbench.example.test/api/v1/threads/t_1/events",
    );

    FakeWebSocket.instances[0].emitOpen();
    FakeWebSocket.instances[0].emitMessage({
      ts: "2026-12-10T00:00:00Z",
      thread_id: "t_1",
      session_id: null,
      seq: 7,
      kind: "snapshot",
      payload: { thread: { id: "t_1" }, session: null },
    });
    expect(frames).toHaveLength(1);

    // Drop the socket; it enters reconnect backoff.
    FakeWebSocket.instances[0].emitClose();
    expect(FakeWebSocket.instances).toHaveLength(1);

    // Tab becomes visible -> reconnects immediately with ?last_seq=7.
    fakeDoc.visibilityState = "visible";
    for (const fn of docListeners.get("visibilitychange") ?? []) fn();
    expect(FakeWebSocket.instances).toHaveLength(2);
    expect(FakeWebSocket.instances[1].url).toBe(
      "wss://workbench.example.test/api/v1/threads/t_1/events?last_seq=7",
    );

    // Drop again -> window "online" reconnects immediately too.
    FakeWebSocket.instances[1].emitClose();
    for (const fn of winListeners.get("online") ?? []) fn();
    expect(FakeWebSocket.instances).toHaveLength(3);

    stream.close();
    expect(winListeners.get("online")?.size ?? 0).toBe(0);
    expect(docListeners.get("visibilitychange")?.size ?? 0).toBe(0);
  });

  it("bootstraps wb_session cookie once when desktop WS closes before opening", async () => {
    const fetchMock = vi.fn().mockResolvedValue({
      ok: true,
      status: 204,
      text: async () => "",
    });
    (globalThis as unknown as { fetch: unknown }).fetch = fetchMock;
    (globalThis as unknown as { window: unknown }).window = {
      workbenchDesktop: {
        getToken: vi.fn().mockResolvedValue("desktop-secret-token"),
      },
    };
    (globalThis as unknown as { document: unknown }).document = undefined;

    const s1 = openThreadEvents("t_1", { onFrame: () => {} });
    const s2 = openThreadEvents("t_2", { onFrame: () => {} });

    // Both sockets close before opening (e.g. 401 before cookie bootstrap).
    FakeWebSocket.instances[0].emitClose();
    FakeWebSocket.instances[1].emitClose();

    await vi.advanceTimersByTimeAsync(0);

    // Deduplicated across all failing sockets: only ONE POST /api/v1/session!
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/session");
    expect(fetchMock.mock.calls[0][1]?.method).toBe("POST");

    s1.close();
    s2.close();
  });

  it("emits deduplicated onStatusChange(true/false) across open, close, and stream.close()", () => {
    const statuses: boolean[] = [];
    const stream = openThreadEvents("t_1", {
      onFrame: () => {},
      onStatusChange: (connected) => statuses.push(connected),
    });

    // Not connected yet while socket is still dialing.
    expect(statuses).toEqual([]);

    FakeWebSocket.instances[0].emitOpen();
    expect(statuses).toEqual([true]);

    // Closing an open socket notifies false once; a second close before reopen
    // does not duplicate false.
    FakeWebSocket.instances[0].emitClose();
    expect(statuses).toEqual([true, false]);

    vi.advanceTimersByTime(500);
    FakeWebSocket.instances[1].emitOpen();
    expect(statuses).toEqual([true, false, true]);

    stream.close();
    expect(statuses).toEqual([true, false, true, false]);
  });
});
