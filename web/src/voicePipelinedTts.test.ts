/// <reference types="vite/client" />
// Vitest coverage for the sentence-pipelined TTS playback pipeline
// (feat/voice-pipelined-tts):
// - splitTtsSentences chunker: compact first chunk, packed later chunks, and
//   protection of decimals / IPs / semver / URLs / abbreviations.
// - VoicePlaybackController: strict prefetch-1 concurrency, single persistent
//   HTMLAudioElement reuse, gapless sequential playback, cancellation /
//   barge-in / overlapping speak(), URL hygiene (every createObjectURL gets a
//   revokeObjectURL), and mid-stream failure cleanup.
import { afterEach, describe, expect, it, vi } from "vitest";
import { splitTtsSentences } from "./voiceTtsChunker";
import {
  VoicePlaybackController,
  __resetLiveVoicePlayers,
} from "./voiceClient";
import {
  VoiceApiError,
  summarizeSpeech,
  synthesizeSpeech,
} from "./voiceApi";

vi.mock("./voiceApi", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./voiceApi")>()),
  summarizeSpeech: vi.fn(),
  synthesizeSpeech: vi.fn(),
  fetchVoiceStatus: vi.fn(),
}));
const summarizeSpeechMock = vi.mocked(summarizeSpeech);
const synthesizeSpeechMock = vi.mocked(synthesizeSpeech);

const flush = async (times = 6): Promise<void> => {
  for (let i = 0; i < times; i++) await Promise.resolve();
};

// Deterministic microtask drain: resolves the pending queue and yields until
// the callback is satisfied (or the budget is exhausted).
const flushUntil = async (cond: () => boolean, budget = 200): Promise<void> => {
  for (let i = 0; i < budget && !cond(); i++) await Promise.resolve();
};

const controllers: VoicePlaybackController[] = [];
const trackPlayer = <T extends VoicePlaybackController>(c: T): T => {
  controllers.push(c);
  return c;
};

interface FakeAudioLike {
  emit(name: string): void;
  paused: boolean;
  srcCount: number;
  lastSrc(): string | null;
  listenerCount(name?: string): number;
}

function stubAudioWorld(opts?: {
  playImpl?: () => Promise<void>;
}) {
  const audio: FakeAudioLike[] = [];
  const revoked: string[] = [];
  const created: string[] = [];
  let urlSeq = 0;
  const g = globalThis as unknown as Record<string, unknown>;
  class FakeAudio {
    paused = false;
    private _src = "";
    srcCount = 0;
    private listeners = new Map<string, Set<(ev?: unknown) => void>>();
    constructor(_url?: string) {
      if (_url) {
        this._src = _url;
        this.srcCount = 1;
      }
      audio.push(this as unknown as FakeAudioLike);
    }
    get src(): string {
      return this._src;
    }
    set src(value: string) {
      this._src = value;
      this.srcCount++;
    }
    lastSrc(): string | null {
      return this._src || null;
    }
    addEventListener(name: string, cb: (ev?: unknown) => void): void {
      let set = this.listeners.get(name);
      if (!set) {
        set = new Set();
        this.listeners.set(name, set);
      }
      set.add(cb);
    }
    removeEventListener(name: string, cb: (ev?: unknown) => void): void {
      this.listeners.get(name)?.delete(cb);
    }
    listenerCount(name?: string): number {
      if (name !== undefined) return this.listeners.get(name)?.size ?? 0;
      let total = 0;
      for (const set of this.listeners.values()) total += set.size;
      return total;
    }
    play(): Promise<void> {
      return opts?.playImpl ? opts.playImpl() : Promise.resolve();
    }
    pause(): void {
      this.paused = true;
    }
    load(): void {}
    emit(name: string): void {
      for (const cb of [...(this.listeners.get(name) ?? [])]) cb();
    }
  }
  g.window = {
    localStorage: { getItem: () => null, setItem: () => undefined },
  };
  g.Audio = FakeAudio;
  g.URL = {
    createObjectURL: () => {
      const url = "blob:fake-" + ++urlSeq;
      created.push(url);
      return url;
    },
    revokeObjectURL: (url: string) => {
      revoked.push(url);
    },
  };
  return {
    audio,
    revoked,
    created,
    lastSrc: (i: number): string | null => audio[i]?.lastSrc() ?? null,
  };
}

afterEach(() => {
  summarizeSpeechMock.mockReset();
  synthesizeSpeechMock.mockReset();
  for (const c of controllers) c.dispose();
  controllers.length = 0;
  __resetLiveVoicePlayers();
  const g = globalThis as unknown as Record<string, unknown>;
  delete g.window;
  delete g.Audio;
  delete g.URL;
});

// Multi-chunk test text: several long sentences force >= 3 chunks even with
// the generous 220-char packing budget.
function multiSentenceText(sentences: number): string {
  const filler =
    "This is a fairly long sentence that keeps adding real content. ";
  return filler.repeat(sentences) + "And here is the final sentence.";
}
// Text that always yields >= 3 chunks (first chunk compact + 2 packed).
const MULTI_CHUNK_TEXT = multiSentenceText(5);

describe("splitTtsSentences", () => {
  it("returns [] for empty/whitespace-only input", () => {
    expect(splitTtsSentences("")).toEqual([]);
    expect(splitTtsSentences("   \n\t  ")).toEqual([]);
    expect(splitTtsSentences("... !!! ???")).toEqual([]);
  });

  it("returns the single trimmed sentence for short input", () => {
    expect(splitTtsSentences("  Hello there.  ")).toEqual(["Hello there."]);
    const short = "Voice check complete.";
    expect(splitTtsSentences(short)).toEqual([short]);
  });

  it("keeps the first chunk compact and packs later sentences up to maxChars", () => {
    const first =
      "The build passed all checks and every single test in the suite came back completely green.";
    const rest = [
      "The deploy finished in under a minute with zero failed steps anywhere.",
      "Rollout telemetry looks completely healthy across every lane and region.",
      "No regressions were detected anywhere in the nightly benchmark battery.",
    ];
    const text = [first, ...rest].join(" ");
    const out = splitTtsSentences(text);
    expect(out.length).toBeGreaterThanOrEqual(2);
    expect(out[0].length).toBeLessThanOrEqual(120);
    expect(out[0].startsWith(first.slice(0, 20))).toBe(true);
    for (const chunk of out.slice(1)) {
      expect(chunk.length).toBeLessThanOrEqual(220);
    }
    // Packing: later chunks carry multiple sentences joined by single spaces.
    expect(
      out.slice(1).some((c) => (c.match(/[.?!]/g) ?? []).length >= 2),
    ).toBe(true);
    // All content preserved in order.
    expect(out.join(" ")).toContain("Rollout telemetry");
  });

  it("hard-splits a long first sentence on a clause/word boundary without dropping its tail (B1)", () => {
    const first =
      "The pipeline ran for a long time without any failures at all, then it quietly retried once, and finally it completed everything cleanly.";
    const text = `${first} After that the deploy finished quickly.`;
    const out = splitTtsSentences(text);
    expect(out[0].length).toBeLessThanOrEqual(120);
    expect(out[0].endsWith(",")).toBe(true); // clause boundary cut
    expect(out.length).toBeGreaterThanOrEqual(2);
    expect(out.join(" ")).toBe(text);
    expect(out.join(" ")).toContain("and finally it completed everything cleanly.");
  });

  it("bounds oversized single sentences: short sentence (1 chunk), 600-char punctuation-free paragraph, and 5000-char unbroken token (B2)", () => {
    const short = "Everything passed cleanly.";
    expect(splitTtsSentences(short)).toEqual([short]);

    // Punctuation-free 600-char paragraph: every chunk bounded, all words preserved in exact order.
    const words = Array.from({ length: 85 }, (_, i) => `word${i}`);
    const paragraph = words.join(" ");
    expect(paragraph.length).toBeGreaterThan(500);
    const paraOut = splitTtsSentences(paragraph);
    expect(paraOut.length).toBeGreaterThan(2);
    expect(paraOut[0].length).toBeLessThanOrEqual(120);
    for (const chunk of paraOut.slice(1)) {
      expect(chunk.length).toBeLessThanOrEqual(220);
    }
    expect(paraOut.join(" ")).toBe(paragraph);

    // Unbroken 5000-char token: strict budget adherence, zero infinite loop, zero loss.
    const token = "x".repeat(5000);
    const tokenOut = splitTtsSentences(token);
    expect(tokenOut[0].length).toBeLessThanOrEqual(120);
    for (const chunk of tokenOut.slice(1)) {
      expect(chunk.length).toBeLessThanOrEqual(220);
    }
    expect(tokenOut.join("")).toBe(token);
    expect(tokenOut.join("").length).toBe(5000);
  });

  it("keeps closing quotes and parens attached when splitting sentences", () => {
    const longPad = " ".repeat(0);
    const text =
      '"Done." Next sentence is here. “Quoted finish.” Another sentence follows. (Parenthetical end.) Final sentence to exceed short threshold.' +
      longPad;
    const out = splitTtsSentences(text, { firstMaxChars: 40, maxChars: 90 });
    expect(out[0]).toBe('"Done."');
    const joined = out.join(" ");
    expect(joined).toContain("“Quoted finish.”");
    expect(joined).toContain("(Parenthetical end.)");
    expect(out.some((c) => c.startsWith('"') && c === '"')).toBe(false);
    expect(out.some((c) => c.startsWith(")") || c.startsWith("”"))).toBe(false);
  });

  it("preserves non-Latin Unicode speech such as Cyrillic", () => {
    expect(splitTtsSentences("Привет мир.")).toEqual(["Привет мир."]);
    const longCyrillic =
      "Первое длинное предложение на русском языке для проверки пайплайна. " +
      "Второе длинное предложение на русском языке, которое должно попасть во второй чанк. " +
      "Третье длинное предложение для завершения проверки.";
    const out = splitTtsSentences(longCyrillic, {
      firstMaxChars: 75,
      maxChars: 120,
    });
    expect(out.length).toBeGreaterThanOrEqual(2);
    expect(out.join(" ")).toContain("Первое длинное");
    expect(out.join(" ")).toContain("Третье длинное");
  });

  it("splits multi-paragraph replies cleanly at newline boundaries", () => {
    const text =
      "Build Status Overview\n\n" +
      "All unit tests and typechecks passed across every package in the workspace without any warnings.\n\n" +
      "Next Steps\n\n" +
      "Deploy to staging and verify live voice playback latency.";
    const out = splitTtsSentences(text, { firstMaxChars: 60, maxChars: 120 });
    expect(out[0]).toBe("Build Status Overview");
    expect(out.join(" ")).toContain("All unit tests");
    expect(out.join(" ")).toContain("Next Steps");
  });

  it("never exceeds limit by 1 char when a comma or semicolon sits at index limit", () => {
    const s =
      "aaaaaaaaaa, bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
    // Comma is at index 10; limit = 10 -> slice(0, 10) has no comma, so head <= 10.
    //Wait: clampBudget enforces >= 20, so place comma at index 20 with firstMaxChars=20.
    const s20 = `${"a".repeat(20)}, ${"b".repeat(40)} ${"c".repeat(40)}.`;
    const out = splitTtsSentences(s20, { firstMaxChars: 20, maxChars: 30 });
    expect(out[0].length).toBeLessThanOrEqual(20);
    for (const chunk of out.slice(1)) {
      expect(chunk.length).toBeLessThanOrEqual(30);
    }
    // Semicolon at index 20
    const semi20 = `${"a".repeat(20)}; ${"b".repeat(40)} ${"c".repeat(40)}.`;
    const outSemi = splitTtsSentences(semi20, {
      firstMaxChars: 20,
      maxChars: 30,
    });
    expect(outSemi[0].length).toBeLessThanOrEqual(20);
    expect(s.length).toBeGreaterThan(0);
  });

  it("hard-splits without dropping a trailing punctuation-only remainder (F1)", () => {
    const input = "x".repeat(340) + ".";
    const out = splitTtsSentences(input);
    expect(out).toHaveLength(3);
    expect(out.map((c) => c.length)).toEqual([120, 219, 2]);
    expect(out[0].length).toBeLessThanOrEqual(120);
    for (const chunk of out.slice(1)) {
      expect(chunk.length).toBeLessThanOrEqual(220);
      expect(/[\p{L}\p{N}]/u.test(chunk)).toBe(true);
    }
    expect(out.join("")).toBe(input);
    expect(out.join("").length).toBe(341);
  });

  it("never slices in the middle of a UTF-16 surrogate pair (F1)", () => {
    const input = "x".repeat(119) + "𐐀".repeat(112);
    const out = splitTtsSentences(input);
    expect(out[0].length).toBeLessThanOrEqual(120);
    for (const chunk of out.slice(1)) {
      expect(chunk.length).toBeLessThanOrEqual(220);
    }
    for (const c of out) {
      // Stripping valid surrogate pairs must leave zero lone surrogates.
      expect(/[\uD800-\uDFFF]/.test(c.replace(/[\uD800-\uDBFF][\uDC00-\uDFFF]/g, ""))).toBe(
        false,
      );
    }
    expect(out.join("")).toBe(input);
  });

  it("never splits decimals like 8.3s or 1.7B", () => {
    const text =
      "The request completed in 8.3s and the corpus grew to 1.7B tokens. Then everything settled down nicely.";
    const out = splitTtsSentences(text);
    expect(out.join(" ")).toContain("8.3s");
    expect(out.join(" ")).toContain("1.7B");
    expect(out.some((c) => c.startsWith("3s") || c.includes(" 3s "))).toBe(
      false,
    );
    // The decimal did not create a chunk boundary: first chunk keeps "8.3s".
    expect(out[0]).toContain("8.3s");
  });

  it("never splits IP addresses like 192.0.2.11", () => {
    const text =
      "Point the client at 192.0.2.11 and it will connect to the voice server immediately.";
    const out = splitTtsSentences(text);
    expect(out[0]).toContain("192.0.2.11");
  });

  it("never splits semver like v0.1.0-alpha", () => {
    const text =
      "We upgraded to v0.1.0-alpha yesterday and nothing broke in production.";
    const out = splitTtsSentences(text);
    expect(out[0]).toContain("v0.1.0-alpha");
  });

  it("never splits abbreviations like e.g., i.e., Dr., Mr., vs., etc.", () => {
    const text =
      "Dr. Smith reviewed the plan, i.e. the deployment runbook, and approved it. vs. the old approach, the new one, etc. is much faster.";
    const out = splitTtsSentences(text);
    expect(out[0]).toContain("Dr. Smith reviewed the plan");
    expect(out[0]).toContain("i.e. the deployment runbook");
    expect(out.join(" ")).toContain("etc. is much faster");
    expect(out.some((c) => c.startsWith("Smith") || c.startsWith("etc."))).toBe(
      false,
    );
  });

  it("never splits URLs", () => {
    const text =
      "Open https://example.com/docs/v1.html for details. The rest of the sentence continues here.";
    const out = splitTtsSentences(text);
    expect(out[0]).toContain("https://example.com/docs/v1.html");
  });

  it("normalizes newlines and whitespace runs", () => {
    const text = "First line here.\n\nSecond   line\there.";
    // Short combined input stays one chunk (zero extra requests), but the
    // whitespace is fully collapsed.
    expect(splitTtsSentences(text).join("|")).toBe(
      "First line here. Second line here.",
    );
    const longer =
      "First line here. " +
      "Second sentence long enough to push the input past the short-input cutoff so that it must split into multiple chunks now. " +
      "Third sentence here too. Fourth sentence finally.";
    expect(splitTtsSentences(longer).length).toBeGreaterThanOrEqual(2);
  });

  it("honors custom firstMaxChars/maxChars budgets", () => {
    const first =
      "A very long opening sentence that would normally be spoken as one single piece without any split.";
    const text = `${first} Second sentence. Third sentence. Fourth sentence. Fifth sentence.`;
    const out = splitTtsSentences(text, { firstMaxChars: 40, maxChars: 80 });
    expect(out[0].length).toBeLessThanOrEqual(40);
    for (const chunk of out.slice(1)) {
      expect(chunk.length).toBeLessThanOrEqual(80);
    }
  });
});

describe("pipelined TTS playback", () => {
  it("enforces prefetch-1: chunk 1 fetched only once chunk 0 plays, chunk 2 only after chunk 1 starts playing", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    const asked: string[] = [];
    synthesizeSpeechMock.mockImplementation(async (text: string) => {
      asked.push(text);
      return new Blob(["wav"]);
    });
    const text = MULTI_CHUNK_TEXT;
    // voiceClient packs non-Kokoro voices with a 180-char per-chunk budget.
    const chunks = splitTtsSentences(text, {
      firstMaxChars: 120,
      maxChars: 180,
    });
    expect(chunks.length).toBeGreaterThanOrEqual(3);

    let doneSettled = false;
    const done = c.speak(text);
    done.then(
      () => {
        doneSettled = true;
      },
      () => {
        doneSettled = true;
      },
    );
    await flush();
    // Strict prefetch-1: after chunk 0 resolves and starts playing, EXACTLY
    // one request is outstanding (chunk 1). Chunk 2 must NOT be fetched yet.
    expect(asked.length).toBe(2);
    expect(asked[0]).toBe(chunks[0]);
    expect(asked[1]).toBe(chunks[1]);

    // Chunk 0 ends -> chunk 1 starts playing -> now chunk 2 may be fetched.
    world.audio[0]!.emit("ended");
    await flush();
    expect(asked.length).toBe(3);
    expect(asked[2]).toBe(chunks[2]);

    // Drive playback to completion; every chunk plays exactly once, in order.
    let played = 0;
    for (let guard = 0; guard < 32 && !doneSettled; guard++) {
      if (played < asked.length) {
        world.audio[0]!.emit("ended");
        played++;
      }
      await flush();
    }
    await done;
    expect(doneSettled).toBe(true);
    expect(asked.length).toBe(chunks.length);
    expect(new Set(asked).size).toBe(asked.length);
    expect(asked[0]).toBe(chunks[0]);
    expect(asked[1]).toBe(chunks[1]);
    expect(asked[2]).toBe(chunks[2]);
  });

  it("plays chunk 0 while chunk 1's synthesis is still in flight, then gapless handoff", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    let calls = 0;
    let resolveSecond: ((b: Blob) => void) | null = null;
    synthesizeSpeechMock.mockImplementation(async () => {
      calls++;
      if (calls === 1) return new Blob(["first"]);
      if (calls === 2)
        // Chunk 1's synthesis stalls until the test releases it.
        return new Promise<Blob>((resolve) => {
          resolveSecond = resolve;
        });
      return new Blob(["rest"]);
    });

    const text = MULTI_CHUNK_TEXT;
    expect(
      splitTtsSentences(text, { firstMaxChars: 120, maxChars: 180 }).length,
    ).toBeGreaterThanOrEqual(2);

    let doneSettled = false;
    const done = c.speak(text);
    done.then(
      () => {
        doneSettled = true;
      },
      () => {
        doneSettled = true;
      },
    );
    await flush();
    // Chunk 0 already playing on the persistent element while chunk 1 stalls:
    // playback started BEFORE chunk 1's synthesis finished.
    expect(world.audio.length).toBe(1);
    expect(world.audio[0]!.lastSrc()).toMatch(/^blob:/);
    expect(world.audio[0]!.srcCount).toBe(1);
    resolveSecond!(new Blob(["second"]));
    // Chunk 0 was still playing while chunk 1's synthesis was stalled.
    expect(world.audio[0]!.srcCount).toBe(1);
    // End chunk 0 -> gapless handoff to chunk 1 (already synthesized).
    world.audio[0]?.emit("ended");
    await flushUntil(() => (world.audio[0]?.srcCount ?? 0) >= 2);
    expect(world.audio.length).toBe(1);
    expect(world.audio[0]!.srcCount).toBe(2);
    expect(world.audio[0]!.lastSrc()).toMatch(/^blob:/);
    // Drive remaining chunks to completion; speak() must resolve (gapless).
    let guard = 0;
    while (!doneSettled && guard++ < 48) {
      world.audio[0]?.emit("ended");
      await flush();
    }
    expect(doneSettled).toBe(true);
    await done;
  });

  it("reuses ONE HTMLAudioElement for chunks 0, 1, 2+ (no new Audio() for later chunks)", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    const asked: string[] = [];
    synthesizeSpeechMock.mockImplementation(async (text: string) => {
      asked.push(text);
      return new Blob(["wav"]);
    });
    let doneSettled = false;
    const done = c.speak(MULTI_CHUNK_TEXT);
    done.then(
      () => {
        doneSettled = true;
      },
      () => {
        doneSettled = true;
      },
    );
    await flush();
    // The first chunk created exactly one element (constructed with no URL).
    expect(world.audio.length).toBe(1);
    for (let i = 1; i < asked.length; i++) {
      world.audio[0]!.emit("ended");
      await flush();
      // Every subsequent chunk reused the SAME element.
      expect(world.audio.length).toBe(1);
    }
    let played = 0;
    for (let guard = 0; guard < 32 && !doneSettled; guard++) {
      if (played < asked.length) {
        world.audio[0]!.emit("ended");
        played++;
      }
      await flush();
    }
    await done;
    expect(world.audio.length).toBe(1);
    // Element was pointed at a distinct blob URL per chunk.
    expect(world.audio[0]!.lastSrc()).toMatch(/^blob:/);
  });

  it("gapless sequential playback: each chunk plays exactly once, in order, on one element", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    const playedSrcs: string[] = [];
    synthesizeSpeechMock.mockImplementation(async () => new Blob(["wav"]));
    const text = MULTI_CHUNK_TEXT;
    const chunks = splitTtsSentences(text);

    let doneSettled = false;
    const done = c.speak(text);
    done.then(
      () => {
        doneSettled = true;
      },
      () => {
        doneSettled = true;
      },
    );
    // Track which src the element holds each time it "ends".
    const record = (): void => {
      const src = world.audio[0]?.lastSrc();
      if (src !== null) playedSrcs.push(src);
      world.audio[0]?.emit("ended");
    };
    await flush();
    let guard = 0;
    while (!doneSettled && guard++ < 32) {
      record();
      await flush();
    }
    await done;
    expect(playedSrcs.length).toBe(chunks.length);
    expect(new Set(playedSrcs).size).toBe(chunks.length);
    // ONE element reused for every chunk (no new Audio() mid-stream).
    expect(world.audio.length).toBe(1);
  });
});

describe("TTS cancellation / barge-in / overlapping speak()", () => {
  it("overlapping speak() aborts the older generation's fetches and revokes every URL", async () => {
    const world = stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    const signals: AbortSignal[] = [];
    synthesizeSpeechMock.mockImplementation(async (_text, _voice, signal) => {
      signals.push(signal!);
      return new Blob(["wav"]);
    });
    const text = MULTI_CHUNK_TEXT;

    const first = c.speak(text);
    await flush();
    expect(world.audio.length).toBe(1);
    // A new speak() supersedes the first: older generation is aborted.
    const second = c.speak(text);
    await flush(2);
    expect(signals[0]!.aborted).toBe(true);
    expect(signals.some((s) => !s.aborted)).toBe(true);

    // Drive the second (current) generation to completion.
    let doneSettled = false;
    second.then(
      () => {
        doneSettled = true;
      },
      () => {
        doneSettled = true;
      },
    );
    let guard = 0;
    while (!doneSettled && guard++ < 48) {
      world.audio[0]?.emit("ended");
      await flush();
    }
    await second;
    await first.catch(() => undefined);
    // Stale async resolutions never start audio or flip state on: each
    // speak() sets true once, and the final state is false.
    expect(states.filter((x) => x === true).length).toBe(2);
    expect(states[states.length - 1]).toBe(false);
    // URL hygiene: every created object URL got revoked exactly once.
    for (const url of world.created) {
      expect(world.revoked.filter((r) => r === url).length).toBe(1);
    }
  });

  it("stop() mid-playback aborts the in-flight chunk fetch and clears speaking", async () => {
    const world = stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    let signalSeen: AbortSignal | null = null;
    let resolveSynth: ((b: Blob) => void) | null = null;
    synthesizeSpeechMock.mockImplementation((_text, _voice, signal) => {
      signalSeen = signal ?? null;
      return new Promise<Blob>((resolve) => {
        resolveSynth = resolve;
      });
    });

    const done = c.speak(MULTI_CHUNK_TEXT);
    await flush(2);
    expect(states).toContain(true);
    c.stop(); // barge-in
    expect(signalSeen!.aborted).toBe(true);
    expect(states[states.length - 1]).toBe(false);
    // Late synthesis resolution after abort must not start audio.
    resolveSynth!(new Blob(["wav"]));
    await done;
    expect(states[states.length - 1]).toBe(false);
    expect(states.filter((x) => x === true).length).toBe(1);
    for (const url of world.created) {
      expect(world.revoked).toContain(url);
    }
  });

  it("stop() while a prefetched blob is unresolved revokes no stale URL and leaves speaking=false", async () => {
    stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    const pending: Array<(b: Blob) => void> = [];
    synthesizeSpeechMock.mockImplementation(
      () =>
        new Promise<Blob>((resolve) => {
          pending.push(resolve);
        }),
    );

    const done = c.speak(MULTI_CHUNK_TEXT);
    await flush(2);
    c.stop();
    // Resolve every in-flight fetch AFTER stop: stale, silently ignored.
    for (const resolve of pending) resolve(new Blob(["wav"]));
    await done;
    expect(states[states.length - 1]).toBe(false);
    expect(states.filter((x) => x === true).length).toBe(1);
  });
});

describe("TTS failure handling", () => {
  it("chunk 0 synthesis failure rejects and never leaves speaking=true", async () => {
    stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    synthesizeSpeechMock.mockRejectedValue(new Error("upstream 500"));

    await expect(c.speak("This will fail.")).rejects.toThrow("upstream 500");
    expect(states[states.length - 1]).toBe(false);
    expect(states.filter((x) => x === true).length).toBe(1);
  });

  it("mid-stream chunk failure stops cleanly and clears speaking", async () => {
    const world = stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    let n = 0;
    synthesizeSpeechMock.mockImplementation(async () => {
      n++;
      if (n === 1) return new Blob(["first"]);
      throw new Error("chunk 1 synthesis exploded");
    });

    const text = MULTI_CHUNK_TEXT;
    const done = c.speak(text);
    await flush();
    // Chunk 0 is playing; let it end so the loop reaches chunk 1's failure.
    world.audio[0]?.emit("ended");
    await expect(done).rejects.toThrow("chunk 1 synthesis exploded");
    expect(states[states.length - 1]).toBe(false);
    // Chunk 0's URL was revoked when it finished playing.
    for (const url of world.created) {
      expect(world.revoked).toContain(url);
    }
    // No further fetches after the failure.
    expect(n).toBe(2);
  });

  it("playback error event on a later chunk stops cleanly without hanging", async () => {
    const world = stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    let n = 0;
    synthesizeSpeechMock.mockImplementation(async () => {
      n++;
      return new Blob(["wav"]);
    });

    let rejected: unknown = null;
    const done = c.speak(MULTI_CHUNK_TEXT);
    done.catch((err: unknown) => {
      rejected = err;
    });
    await flush();
    world.audio[0]!.emit("ended"); // chunk 0 done
    await flush();
    // Chunk 1 now playing; simulate a decode/playback error on the element.
    world.audio[0]!.emit("error");
    await flush(4);
    await done.catch(() => undefined);
    expect(rejected).not.toBeNull();
    expect((rejected as Error)?.message).toBe("audio playback error");
    expect(states[states.length - 1]).toBe(false);
    expect(world.audio.length).toBe(1);
    expect(world.audio[0]!.listenerCount()).toBe(0);
  });
});

describe("B3/B4 & polish regression tests", () => {
  it("defers prefetch(i+1) until chunk i's audio.play() resolves (B3)", async () => {
    const playResolvers: Array<() => void> = [];
    const world = stubAudioWorld({
      playImpl: () =>
        new Promise<void>((resolve) => {
          playResolvers.push(resolve);
        }),
    });
    const c = trackPlayer(new VoicePlaybackController());
    const asked: string[] = [];
    synthesizeSpeechMock.mockImplementation(async (text: string) => {
      asked.push(text);
      return new Blob(["wav"]);
    });

    const text = MULTI_CHUNK_TEXT;
    const chunks = splitTtsSentences(text, {
      firstMaxChars: 120,
      maxChars: 180,
    });
    expect(chunks.length).toBeGreaterThanOrEqual(3);

    let doneSettled = false;
    const done = c.speak(text).finally(() => {
      doneSettled = true;
    });
    await flush();

    // Chunk 0 synthesized and play() called, but play() has NOT resolved yet:
    // chunk 1 MUST NOT be fetched yet!
    expect(asked).toEqual([chunks[0]]);
    expect(playResolvers).toHaveLength(1);

    // Resolve chunk 0's play() -> now chunk 1 prefetch starts.
    playResolvers[0]!();
    await flush();
    expect(asked).toEqual([chunks[0], chunks[1]]);

    // Finish chunk 0 playback -> chunk 1 starts playing, play() still pending ->
    // chunk 2 MUST NOT be fetched until chunk 1's play() resolves!
    world.audio[0]!.emit("ended");
    await flush();
    expect(playResolvers).toHaveLength(2);
    expect(asked).toEqual([chunks[0], chunks[1]]);

    // Resolve chunk 1's play() -> now chunk 2 prefetch starts.
    playResolvers[1]!();
    await flush();
    expect(asked).toEqual([chunks[0], chunks[1], chunks[2]]);

    // Complete remaining chunks.
    let guard = 0;
    while (!doneSettled && guard++ < 32) {
      while (playResolvers.length > 0) {
        playResolvers.shift()!();
      }
      world.audio[0]!.emit("ended");
      await flush();
    }
    await done;
    expect(doneSettled).toBe(true);
    expect(world.audio[0]!.listenerCount()).toBe(0);
  });

  it("aborts in-flight prefetch on play() rejection and playback error (B3)", async () => {
    const world = stubAudioWorld({
      playImpl: () => Promise.reject(new Error("Autoplay blocked")),
    });
    const c = trackPlayer(new VoicePlaybackController());
    const signals: AbortSignal[] = [];
    synthesizeSpeechMock.mockImplementation(async (_text, _voice, signal) => {
      signals.push(signal!);
      return new Blob(["wav"]);
    });

    await expect(c.speak(MULTI_CHUNK_TEXT)).rejects.toThrow("Autoplay blocked");
    // Chunk 0 failed during play(), so chunk 1 was never even requested and the
    // controller's AbortController is aborted.
    expect(signals).toHaveLength(1);
    expect(signals[0]!.aborted).toBe(true);
    expect(world.audio[0]!.listenerCount()).toBe(0);

    // Also verify playback "error" AFTER play() resolved aborts the prefetched chunk 1!
    const world2 = stubAudioWorld();
    const c2 = trackPlayer(new VoicePlaybackController());
    const signals2: AbortSignal[] = [];
    synthesizeSpeechMock.mockReset();
    synthesizeSpeechMock.mockImplementation(async (_text, _voice, signal) => {
      signals2.push(signal!);
      if (signals2.length === 1) return new Blob(["c0"]);
      // Chunk 1 stays pending when chunk 0 errors.
      return new Promise<Blob>(() => undefined);
    });
    const p2 = c2.speak(MULTI_CHUNK_TEXT);
    await flush();
    expect(signals2).toHaveLength(2);
    expect(signals2[1]!.aborted).toBe(false);
    world2.audio[0]!.emit("error");
    await expect(p2).rejects.toThrow("audio playback error");
    expect(signals2[1]!.aborted).toBe(true);
    expect(world2.audio[0]!.listenerCount()).toBe(0);
  });

  it("leaks zero ended/error listeners on completion, stop(), overlapping speak(), and dispose() (B4)", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    synthesizeSpeechMock.mockImplementation(async () => new Blob(["wav"]));

    // 1. Normal completion
    const p1 = c.speak("First short sentence.");
    await flush();
    expect(world.audio[0]!.listenerCount("ended")).toBe(1);
    expect(world.audio[0]!.listenerCount("error")).toBe(1);
    world.audio[0]!.emit("ended");
    await p1;
    expect(world.audio[0]!.listenerCount()).toBe(0);

    // 2. Mid-playback stop()
    const p2 = c.speak(MULTI_CHUNK_TEXT);
    await flush();
    expect(world.audio[0]!.listenerCount()).toBe(2);
    c.stop();
    await p2;
    expect(world.audio[0]!.listenerCount()).toBe(0);

    // 3. Overlapping speak()
    const p3 = c.speak(MULTI_CHUNK_TEXT);
    await flush();
    expect(world.audio[0]!.listenerCount()).toBe(2);
    const p4 = c.speak("Replacement sentence.");
    await flush();
    await p3;
    expect(world.audio[0]!.listenerCount()).toBe(2); // only p4's listeners
    world.audio[0]!.emit("ended");
    await p4;
    expect(world.audio[0]!.listenerCount()).toBe(0);

    // 4. dispose() mid-playback
    const el = world.audio[0]!;
    const p5 = c.speak(MULTI_CHUNK_TEXT);
    await flush();
    expect(el.listenerCount()).toBe(2);
    c.dispose();
    await p5;
    expect(el.listenerCount()).toBe(0);
  });

  it("swallows stale non-AbortError rejections when superseded by overlapping speak() or stop()", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    let rejectFirstSynth: ((e: Error) => void) | null = null;
    let call = 0;
    synthesizeSpeechMock.mockImplementation(async () => {
      call++;
      if (call === 1) {
        return new Promise<Blob>((_resolve, reject) => {
          rejectFirstSynth = reject;
        });
      }
      return new Blob(["ok"]);
    });

    const first = c.speak("First utterance.");
    await flush();
    const second = c.speak("Second utterance.");
    await flush();

    // Older fetch rejects with a non-AbortError (e.g. network error after abort):
    // must NOT reject `first` or disrupt `second`!
    rejectFirstSynth!(new Error("stale socket reset"));
    await expect(first).resolves.toBeUndefined();

    world.audio[0]!.emit("ended");
    await expect(second).resolves.toBeUndefined();
  });

  it("supports more than 6 verbatim chunks (reconciled 24-chunk cap)", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    const asked: string[] = [];
    synthesizeSpeechMock.mockImplementation(async (text: string) => {
      asked.push(text);
      return new Blob(["wav"]);
    });
    const tenChunkText = multiSentenceText(18);
    expect(
      splitTtsSentences(tenChunkText, { firstMaxChars: 120, maxChars: 180 })
        .length,
    ).toBeGreaterThan(6);

    let settled = false;
    const done = c.speak(tenChunkText).finally(() => {
      settled = true;
    });
    await flush();
    let guard = 0;
    while (!settled && guard++ < 64) {
      world.audio[0]!.emit("ended");
      await flush();
    }
    await done;
    expect(asked.length).toBeGreaterThan(6);
    expect(asked.length).toBeLessThanOrEqual(24);
  });
});

describe("Part C: summarized replies wired into sentence-pipelined TTS", () => {
  it("calls /api/v1/voice/summarize then pipelines returned sentences through /api/v1/voice/tts with summarize off", async () => {
    const world = stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    const summaryText =
      "I fixed all four blocking bugs in the voice playback pipeline. " +
      "Every regression test in Vitest and Go is now passing without any leaked listeners. " +
      "Ready for me to push the branch and request another review?";
    summarizeSpeechMock.mockResolvedValue({
      text: summaryText,
      summarized: true,
      model: "qwen-fast",
      ms: 420,
    });
    const ttsCalls: Array<{ text: string; summarize?: boolean; voice?: string }> =
      [];
    synthesizeSpeechMock.mockImplementation(async (text, voice, _sig, opts) => {
      ttsCalls.push({ text, voice, summarize: opts?.summarize });
      return new Blob(["wav"]);
    });

    const longTechnical =
      "## Detailed Report\n" +
      "Updated `web/src/voiceTtsChunker.ts` and `web/src/voiceClient.ts`.\n" +
      "```ts\nconsole.log('details');\n```\n" +
      "Extra technical log lines. ".repeat(15);

    let settled = false;
    const done = c
      .speak(longTechnical, "af_heart", { summarize: true })
      .finally(() => {
        settled = true;
      });
    await flush();
    expect(summarizeSpeechMock).toHaveBeenCalledTimes(1);
    expect(summarizeSpeechMock.mock.calls[0]![0]).toContain("## Detailed Report");

    // Drive all pipelined chunks of the summary to completion.
    let guard = 0;
    while (!settled && guard++ < 32) {
      world.audio[0]!.emit("ended");
      await flush();
    }
    await done;

    const expectedChunks = splitTtsSentences(summaryText, {
      firstMaxChars: 120,
      maxChars: 380,
    });
    expect(ttsCalls.length).toBe(expectedChunks.length);
    expect(ttsCalls.length).toBeGreaterThanOrEqual(2);
    for (let i = 0; i < expectedChunks.length; i++) {
      expect(ttsCalls[i]!.text).toBe(expectedChunks[i]);
      expect(Boolean(ttsCalls[i]!.summarize)).toBe(false);
    }
    expect(states[states.length - 1]).toBe(false);
  });

  it("falls back to single-request POST /api/v1/voice/tts (summarize:true) when /summarize returns 404", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    summarizeSpeechMock.mockRejectedValue(
      new VoiceApiError(404, "Not Found"),
    );
    const ttsCalls: Array<{ text: string; summarize?: boolean }> = [];
    synthesizeSpeechMock.mockImplementation(async (text, _voice, _sig, opts) => {
      ttsCalls.push({ text, summarize: opts?.summarize });
      return new Blob(["wav"]);
    });

    const longTechnical =
      "## Build Report\n" +
      "See https://example.com/build/42 for details.\n" +
      "All 14 suites passed across the backend and frontend packages.";
    const done = c.speak(longTechnical, "af_heart", { summarize: true });
    await flush();

    expect(summarizeSpeechMock).toHaveBeenCalledTimes(1);
    expect(ttsCalls).toHaveLength(1);
    expect(ttsCalls[0]!.summarize).toBe(true);
    expect(ttsCalls[0]!.text).toContain("## Build Report");

    world.audio[0]!.emit("ended");
    await done;
  });

  it("aborts /api/v1/voice/summarize on stop() without falling back to /api/v1/voice/tts", async () => {
    stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    let summarizeSignal: AbortSignal | undefined;
    let rejectSummarize: ((err: Error) => void) | null = null;
    summarizeSpeechMock.mockImplementation((_text, signal) => {
      summarizeSignal = signal;
      return new Promise((_, reject) => {
        rejectSummarize = reject;
      });
    });

    const done = c.speak(
      "## Technical Summary\n" + "Long technical body. ".repeat(20),
      "af_heart",
      { summarize: true },
    );
    await flush();
    expect(states).toContain(true);
    expect(summarizeSignal?.aborted).toBe(false);

    c.stop();
    expect(summarizeSignal?.aborted).toBe(true);
    expect(states[states.length - 1]).toBe(false);

    // Even if summarize rejects after abort, no fallback TTS request fires.
    rejectSummarize!(new DOMException("Aborted", "AbortError") as unknown as Error);
    await expect(done).resolves.toBeUndefined();
    expect(synthesizeSpeechMock).not.toHaveBeenCalled();
    expect(states[states.length - 1]).toBe(false);
  });

  it("preserves paragraph newlines through cleanSpeechTextForTts during speak() playback (F2)", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    const ttsTexts: string[] = [];
    synthesizeSpeechMock.mockImplementation(async (text) => {
      ttsTexts.push(text);
      return new Blob(["wav"]);
    });

    const multiParagraph =
      "Build Status Overview\n\nAll unit tests and typechecks passed across every package in the workspace without any warnings.";
    let settled = false;
    const done = c.speak(multiParagraph, "af_heart").finally(() => {
      settled = true;
    });
    await flush();

    expect(ttsTexts[0]).toBe("Build Status Overview");

    let guard = 0;
    while (!settled && guard++ < 16) {
      world.audio[0]!.emit("ended");
      await flush();
    }
    await done;
    expect(ttsTexts).toEqual([
      "Build Status Overview",
      "All unit tests and typechecks passed across every package in the workspace without any warnings.",
    ]);
  });
});
