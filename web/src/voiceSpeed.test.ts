// Vitest for the speed plumbing (Track V3): clampSpeechSpeed, the persisted
// wb.voiceSpeed default of 1.15x, and the voiceApi TTS body carrying speed.
//
// The repo runs Vitest in the node environment (no jsdom), so the DOM-backed
// loadVoiceSpeed/saveVoiceSpeed are exercised with a minimal window stub.

import { afterEach, describe, expect, it, vi } from "vitest";

import {
  DEFAULT_VOICE_SPEED,
  MAX_VOICE_SPEED,
  MIN_VOICE_SPEED,
  loadVoiceSpeed,
  saveVoiceSpeed,
} from "./voiceClient";
import { clampSpeechSpeed, synthesizeSpeech } from "./voiceApi";

interface MemWindow {
  store: Map<string, string>;
  w: Window & typeof globalThis;
}

function stubWindow(): MemWindow {
  const store = new Map<string, string>();
  const w = {
    localStorage: {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => {
        store.set(k, v);
      },
      removeItem: (k: string) => {
        store.delete(k);
      },
    },
  } as unknown as Window & typeof globalThis;
  vi.stubGlobal("window", w);
  return { store, w };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("clampSpeechSpeed", () => {
  it("clamps into 0.75..1.50", () => {
    expect(clampSpeechSpeed(0.1)).toBe(MIN_VOICE_SPEED);
    expect(clampSpeechSpeed(1.15)).toBe(1.15);
    expect(clampSpeechSpeed(9)).toBe(MAX_VOICE_SPEED);
  });

  it("drops undefined / non-finite", () => {
    expect(clampSpeechSpeed(undefined)).toBeUndefined();
    expect(clampSpeechSpeed(Number.NaN)).toBeUndefined();
    expect(clampSpeechSpeed(Number.POSITIVE_INFINITY)).toBeUndefined();
  });
});

describe("loadVoiceSpeed / saveVoiceSpeed", () => {
  it("defaults to 1.15x when nothing is persisted", () => {
    stubWindow();
    expect(DEFAULT_VOICE_SPEED).toBe(1.15);
    expect(loadVoiceSpeed()).toBe(1.15);
  });

  it("persists clamped values under wb.voiceSpeed", () => {
    const { store } = stubWindow();
    saveVoiceSpeed(1.25);
    expect(store.get("wb.voiceSpeed")).toBe("1.25");
    expect(loadVoiceSpeed()).toBe(1.25);
    saveVoiceSpeed(5);
    expect(loadVoiceSpeed()).toBe(1.5);
    saveVoiceSpeed(0.2);
    expect(loadVoiceSpeed()).toBe(0.75);
  });

  it("falls back to the default on garbage / non-finite", () => {
    const { store } = stubWindow();
    store.set("wb.voiceSpeed", "fast");
    expect(loadVoiceSpeed()).toBe(1.15);
    store.set("wb.voiceSpeed", "NaN-ish");
    expect(loadVoiceSpeed()).toBe(1.15);
  });

  it("returns the default without a window (SSR / node)", () => {
    vi.stubGlobal("window", undefined);
    expect(loadVoiceSpeed()).toBe(1.15);
  });
});

describe("synthesizeSpeech forwards speed", () => {
  function stubFetch(): { calls: Array<[string, string | undefined]> } {
    const calls: Array<[string, string | undefined]> = [];
    const fetchImpl = vi.fn(async (url: string, init?: RequestInit) => {
      calls.push([url, init?.body as string | undefined]);
      return new Response(new Uint8Array([1, 2, 3]), {
        status: 200,
        headers: { "Content-Type": "audio/mpeg" },
      });
    });
    vi.stubGlobal("fetch", fetchImpl);
    return { calls };
  }

  it("includes a clamped speed in the POST body", async () => {
    const { calls } = stubFetch();
    vi.stubGlobal("window", {});
    await synthesizeSpeech("hello", undefined, undefined, { speed: 1.15 });
    const body = JSON.parse(calls[0]?.[1] ?? "{}");
    expect(body.speed).toBe(1.15);
  });

  it("omits speed when unset and clamps out-of-range", async () => {
    const { calls } = stubFetch();
    vi.stubGlobal("window", {});
    await synthesizeSpeech("hello");
    expect(JSON.parse(calls[0]?.[1] ?? "{}").speed).toBeUndefined();
    await synthesizeSpeech("hello", undefined, undefined, { speed: 42 });
    expect(JSON.parse(calls[1]?.[1] ?? "{}").speed).toBe(1.5);
  });
});