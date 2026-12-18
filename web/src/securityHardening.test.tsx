/// <reference types="vite/client" />
// Wave 2 Security & Quality Fix PR #3 (Drill-Sergeant Audit #2): unit tests
// for the frontend hardening —
//   1. safeHttpUrl() uniform HTTP(S) guard (P1),
//   2. laneCapacityApi riding the SINGLE shared desktopToken() cache from
//      api.ts, invalidated by clearDesktopTokenCache() (P1),
//   3. VoiceControls killing an in-flight push-to-talk mic on unmount (P2),
//      and VoiceRecorderController.stopAll() tearing down both mic paths.
//
// Pure-Node environment (no jsdom): like voiceClient.test.ts, every
// window/navigator/MediaRecorder touch is stubbed at use time.
import { afterEach, describe, expect, it, vi } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";

vi.mock("./voiceApi", () => ({
  fetchVoices: vi.fn(async () => ({ voices: [] })),
  transcribeAudio: vi.fn(async () => ""),
  // Resolve with a status (not hang/undefined): the shared probe caches
  // failures as null and VoiceControls mutes the Dictate button on !available.
  fetchVoiceStatus: vi.fn(async () => ({ available: true })),
}));

import { ApiError, clearDesktopTokenCache, desktopToken, safeHttpUrl } from "./api";
import { fetchLaneCapacity } from "./laneCapacityApi";
import { ThreadPullsBar } from "./OperatorPanels";
import { VoiceRecorderController, __resetSharedVoiceProbe } from "./voiceClient";

type Globalish = Record<string, unknown>;

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  const g = globalThis as unknown as Globalish;
  delete g.window;
  delete g.navigator;
  delete g.MediaRecorder;
  clearDesktopTokenCache();
  __resetSharedVoiceProbe();
});

// --- safeHttpUrl uniform guard ------------------------------------------------

describe("safeHttpUrl — only http(s) survives", () => {
  it("accepts plain http:// and https:// URLs (case-insensitive scheme)", () => {
    expect(safeHttpUrl("https://git.example.org/o/r/pulls/42")).toBe(
      "https://git.example.org/o/r/pulls/42",
    );
    expect(safeHttpUrl("http://localhost:8080/callback?code=x")).toBe(
      "http://localhost:8080/callback?code=x",
    );
    expect(safeHttpUrl("HTTPS://Antigravity.google/oauth-callback?a=1")).toBe(
      "HTTPS://Antigravity.google/oauth-callback?a=1",
    );
  });

  it("rejects javascript:, data:, and other non-HTTP schemes", () => {
    expect(safeHttpUrl("javascript:alert(1)")).toBeNull();
    expect(safeHttpUrl("JaVaScRiPt:alert(document.cookie)")).toBeNull();
    expect(safeHttpUrl("data:text/html,<script>alert(1)</script>")).toBeNull();
    expect(safeHttpUrl("vbscript:msgbox(1)")).toBeNull();
    expect(safeHttpUrl("file:///etc/passwd")).toBeNull();
    expect(safeHttpUrl("//git.example.org/protocol-relative")).toBeNull();
  });

  it("rejects empty strings and leading/trailing whitespace tricks", () => {
    expect(safeHttpUrl("")).toBeNull();
    expect(safeHttpUrl("   ")).toBeNull();
    expect(safeHttpUrl("  https://git.example.org/x")).toBeNull();
    expect(safeHttpUrl("https://git.example.org/x ")).toBeNull();
    expect(safeHttpUrl("\thttps://git.example.org/x")).toBeNull();
    expect(safeHttpUrl("https://git.example.org/x\n")).toBeNull();
    // Control characters embedded anywhere (browsers strip them before
    // scheme parsing) are rejected too.
    expect(safeHttpUrl("java\u0000script:alert(1)")).toBeNull();
    expect(safeHttpUrl("http\u007f://git.example.org/x")).toBeNull();
  });
});

// --- shared desktopToken cache ------------------------------------------------

describe("laneCapacityApi rides the shared api.ts token cache", () => {
  it("reuses the cached bridge token (one IPC call, then TTL hit) and sends it as Bearer", async () => {
    const getToken = vi.fn(async () => "tok-shared");
    const g = globalThis as unknown as Globalish;
    g.window = { workbenchDesktop: { getToken } };
    let authHeader: string | undefined;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_url: string, init?: RequestInit) => {
        const h = init?.headers as Record<string, string> | undefined;
        authHeader = h?.["Authorization"];
        return new Response(JSON.stringify({ lanes: [], total_used: 0, total_max: 8, updated_at: "" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }),
    );

    const t1 = await desktopToken();
    await fetchLaneCapacity();
    await fetchLaneCapacity();
    // One IPC round-trip for both the direct call and both polls (5s TTL).
    expect(getToken).toHaveBeenCalledTimes(1);
    expect(t1).toBe("tok-shared");
    expect(authHeader).toBe("Bearer tok-shared");
  });

  it("clearDesktopTokenCache() forces the next poll to re-ask the bridge", async () => {
    let current = "tok-old";
    const getToken = vi.fn(async () => current);
    const g = globalThis as unknown as Globalish;
    g.window = { workbenchDesktop: { getToken } };
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        new Response(JSON.stringify({ lanes: [], total_used: 0, total_max: 8, updated_at: "" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
      ),
    );

    expect(await desktopToken()).toBe("tok-old");
    clearDesktopTokenCache(); // rotation
    current = "tok-new";
    expect(await desktopToken()).toBe("tok-new");
    expect(getToken).toHaveBeenCalledTimes(2);
  });

  it("a 401 on the lane capacity poll invalidates the shared cache (ApiError thrown)", async () => {
    const getToken = vi.fn(async () => "tok-revoked");
    const g = globalThis as unknown as Globalish;
    g.window = { workbenchDesktop: { getToken } };
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("revoked", { status: 401 })),
    );

    await desktopToken(); // warms the shared cache
    expect(getToken).toHaveBeenCalledTimes(1);
    await expect(fetchLaneCapacity()).rejects.toThrow(ApiError);
    // The 401 path dropped the shared cache; the next call re-asks the shell.
    expect(await desktopToken()).toBe("tok-revoked");
    expect(getToken).toHaveBeenCalledTimes(2);
  });

  it("no bridge → cached null token, no Authorization header on the poll", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_url: string, init?: RequestInit) => {
        const h = init?.headers as Record<string, string> | undefined;
        expect(h?.["Authorization"]).toBeUndefined();
        return new Response(JSON.stringify({ lanes: [], total_used: 0, total_max: 8, updated_at: "" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }),
    );
    expect(await desktopToken()).toBeNull();
    await fetchLaneCapacity();
  });
});

// --- mic teardown --------------------------------------------------------------

function stubMicWorld(): { trackStop: ReturnType<typeof vi.fn> } {
  const g = globalThis as unknown as Globalish;
  const trackStop = vi.fn();
  class FakeMediaRecorder {
    static isTypeSupported = () => true;
    state: "inactive" | "recording" = "inactive";
    mimeType = "audio/webm;codecs=opus";
    ondataavailable: ((ev: { data: Blob }) => void) | null = null;
    onstop: (() => void) | null = null;
    start(): void {
      this.state = "recording";
    }
    stop(): void {
      if (this.state === "inactive") return;
      this.state = "inactive";
      this.ondataavailable?.({ data: new Blob([new Uint8Array(2048)]) });
      this.onstop?.();
    }
  }
  const getUserMedia = vi.fn(async () => ({
    getTracks: () => [{ stop: trackStop }],
  }));
  g.navigator = { mediaDevices: { getUserMedia } };
  g.MediaRecorder = FakeMediaRecorder;
  return { trackStop };
}

describe("VoiceRecorderController.stopAll()", () => {
  it("stops an in-flight push-to-talk MediaRecorder and its mic tracks", async () => {
    const { trackStop } = stubMicWorld();
    const rec = new VoiceRecorderController();
    await rec.startRecording();
    rec.stopAll();
    expect(trackStop).toHaveBeenCalled();
  });

  it("is idempotent when nothing is running", () => {
    stubMicWorld();
    const rec = new VoiceRecorderController();
    expect(() => rec.stopAll()).not.toThrow();
    expect(() => rec.stopAll()).not.toThrow();
  });
});

describe("ThreadPullsBar — safeHttpUrl guard (Audit #2 P1)", () => {
  const baseProps = {
    pulls: [],
    linkOpen: false,
    onCloseLink: () => {},
    onLink: async () => true,
    onUnlink: async () => {},
    onWatch: async () => {},
    onUnwatch: async () => {},
  };
  const makePull = (webUrl: string) => ({
    id: "pr_1",
    thread_id: "t_1",
    repo_url: "https://git.example.org/o/r",
    number: 42,
    web_url: webUrl,
    title: "test pull",
    head_ref: "feat/x",
    base_ref: "main",
    watch_state: "unwatched" as const,
    pr_state: "open" as const,
    merged: false,
    head_sha: "abc123",
    ci_state: "success" as const,
    comment_count: 0,
    escalated: false,
    updated_at: "2026-12-05T12:00:00Z",
  });

  it("renders an https anchor for a safe web_url", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar {...baseProps} pulls={[makePull("https://git.example.org/o/r/pulls/42")]} />,
    );
    expect(html).toContain('href="https://git.example.org/o/r/pulls/42"');
    expect(html).toContain("pr-chip-link");
  });

  it("renders NO navigable anchor for a javascript: web_url (degrades to a chip title)", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar {...baseProps} pulls={[makePull("javascript:alert(1)")]} />,
    );
    expect(html).not.toContain("<a");
    expect(html).not.toContain("javascript:");
    expect(html).toContain("#42");
    expect(html).toContain("test pull");
  });

  it("renders NO navigable anchor for a data: web_url", () => {
    const html = renderToStaticMarkup(
      <ThreadPullsBar
        {...baseProps}
        pulls={[makePull("data:text/html,<script>alert(1)</script>")] }
      />,
    );
    expect(html).not.toContain("<a");
    expect(html).not.toContain("data:text/html");
  });
});