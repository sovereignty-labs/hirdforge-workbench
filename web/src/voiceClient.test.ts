/// <reference types="vite/client" />
// Pure-Node Vitest unit tests for the pure helpers in voiceClient. No jsdom,
// no node:fs — the module is import-safe in Node because every window/Audio
// touch happens at use time inside the controllers, not at module load.
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  AutoSpeakTracker,
  DEFAULT_HANDS_FREE_SILENCE_MS,
  DEFAULT_MAX_UTTERANCE_MS,
  DEFAULT_POST_PLAYBACK_COOLDOWN_MS,
  SILENT_WAV_DATA_URI,
  VOICE_AUDIO_CONSTRAINTS,
  VOICE_STATUS_REPROBE_MS,
  VoicePlaybackController,
  VoiceRecorderController,
  __resetLiveVoicePlayers,
  __resetSharedVoiceProbe,
  audioExtensionForMime,
  audioFilenameForBlob,
  computeRmsLevel,
  getSharedVoiceProbe,
  loadAutoSpeakPreference,
  loadPreferredVoice,
  loadVoiceSummarizePref,
  pickMimeType,
  saveAutoSpeakPreference,
  savePreferredVoice,
  saveVoiceSummarizePref,
  speechChunkLimit,
  splitSpeechChunks,
  unlockVoicePlayback,
  stripMarkdownForSpeech,
  type AutoSpeakMessageLike,
} from "./voiceClient";
import VOICE_CONTROLS_CSS from "./voiceControls.css?raw";
import INDEX_HTML from "../index.html?raw";
import MANIFEST_RAW from "../public/manifest.webmanifest?raw";
import {
  VoiceApiError,
  fetchVoiceStatus,
  summarizeSpeech,
  synthesizeSpeech,
} from "./voiceApi";

// --- VoicePlaybackController state machine -----------------------------------
// The controller touches window/Audio/URL at use time only, so a stubbed
// global environment plus a mocked synthesizeSpeech exercises the full state
// machine in pure Node.

vi.mock("./voiceApi", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./voiceApi")>()),
  summarizeSpeech: vi.fn(),
  synthesizeSpeech: vi.fn(),
  fetchVoiceStatus: vi.fn(),
}));
const summarizeSpeechMock = vi.mocked(summarizeSpeech);
const synthesizeSpeechMock = vi.mocked(synthesizeSpeech);
const fetchVoiceStatusMock = vi.mocked(fetchVoiceStatus);

const flush = async (times = 6): Promise<void> => {
  for (let i = 0; i < times; i++) await Promise.resolve();
};

interface FakeAudioLike {
  emit(name: string): void;
  pause(): void;
  lastSrc: () => string | null;
}

// Minimal HTMLAudioElement stand-in: play() resolves, and the test triggers
// the chunk's "ended" event to complete playback.
function stubAudioWorld() {
  const audio: FakeAudioLike[] = [];
  const revoked: string[] = [];
  const g = globalThis as unknown as Record<string, unknown>;
  class FakeAudio {
    paused = false;
    src = "";
    private listeners: Record<string, ((ev?: unknown) => void)[]> = {};
    constructor(_url?: string) {
      if (_url) this.src = _url;
      audio.push(this as unknown as FakeAudioLike);
    }
    lastSrc(): string | null {
      return this.src || null;
    }
    addEventListener(name: string, cb: (ev?: unknown) => void): void {
      (this.listeners[name] ??= []).push(cb);
    }
    removeEventListener(): void {}
    play(): Promise<void> {
      return Promise.resolve();
    }
    pause(): void {
      this.paused = true;
    }
    load(): void {}
    emit(name: string): void {
      for (const cb of this.listeners[name] ?? []) cb();
    }
  }
  g.window = {
    localStorage: {
      getItem: () => null,
      setItem: () => undefined,
    },
  };
  g.Audio = FakeAudio;
  g.URL = {
    createObjectURL: () => "blob:fake-" + audio.length,
    revokeObjectURL: (url: string) => {
      revoked.push(url);
    },
  };
  return {
    audio,
    revoked,
    lastSrc: (i: number): string | null => audio[i]?.lastSrc() ?? null,
  };
}

afterEach(() => {
  vi.useRealTimers();
  summarizeSpeechMock.mockReset();
  synthesizeSpeechMock.mockReset();
  // Dispose any controllers registered by this test so the module-level
  // gesture-unlock registry never leaks across tests.
  for (const c of livePlaybackControllers) c.dispose();
  livePlaybackControllers.clear();
  __resetLiveVoicePlayers();
  const g = globalThis as unknown as Record<string, unknown>;
  delete g.window;
  delete g.Audio;
  delete g.URL;
  delete g.navigator;
  delete g.AudioContext;
  delete g.MediaRecorder;
});

function stubMicWorld(opts: { chunkBytes?: number; asyncStop?: boolean } = {}) {
  const g = globalThis as unknown as Record<string, unknown>;
  let micLevel = 0;
  let chunkBytes = opts.chunkBytes ?? 2048;
  const asyncStop = opts.asyncStop ?? false;
  const trackStop = vi.fn();
  const getUserMedia = vi.fn(async () => ({
    getTracks: () => [{ stop: trackStop }],
  }));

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
      const emit = (
        onData: ((ev: { data: Blob }) => void) | null,
        onStop: (() => void) | null,
      ) => {
        if (chunkBytes > 0) {
          onData?.({ data: new Blob([new Uint8Array(chunkBytes)]) });
        }
        onStop?.();
      };
      if (asyncStop) {
        const cachedData = this.ondataavailable;
        const cachedStop = this.onstop;
        void Promise.resolve().then(() => {
          emit(this.ondataavailable ?? cachedData, this.onstop ?? cachedStop);
        });
      } else {
        emit(this.ondataavailable, this.onstop);
      }
    }
  }

  class FakeAudioContext {
    createMediaStreamSource() {
      return { connect: () => undefined };
    }
    createAnalyser() {
      return {
        fftSize: 2048,
        getFloatTimeDomainData: (buf: Float32Array) => {
          buf.fill(micLevel);
        },
      };
    }
    resume() {
      return Promise.resolve();
    }
    close() {
      return Promise.resolve();
    }
  }

  g.navigator = { mediaDevices: { getUserMedia } };
  g.AudioContext = FakeAudioContext;
  g.MediaRecorder = FakeMediaRecorder;

  return {
    getUserMedia,
    trackStop,
    setMicLevel: (level: number) => {
      micLevel = level;
    },
    setChunkBytes: (bytes: number) => {
      chunkBytes = bytes;
    },
  };
}

describe("VoicePlaybackController state transitions", () => {
  it("notifies speaking=true on speak and back to false on normal finish", async () => {
    const world = stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    synthesizeSpeechMock.mockImplementation(async () => new Blob(["wav"]));

    const done = c.speak("Hello there. General Kenobi.");
    await flush();
    expect(states).toContain(true);
    // The chunk finished playing: fire its ended event.
    world.audio[0]!.emit("ended");
    await done;
    expect(states[states.length - 1]).toBe(false);
    expect(states.filter((x) => x === true)).toHaveLength(1);
    expect(states.filter((x) => x === false)).toHaveLength(1);
  });

  it("never leaves `speaking` stuck true after a synthesis error", async () => {
    stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    synthesizeSpeechMock.mockRejectedValue(new Error("upstream 500"));

    await expect(c.speak("This will fail.")).rejects.toThrow("upstream 500");
    expect(states.filter((x) => x === false).length).toBeGreaterThanOrEqual(1);
    expect(states[states.length - 1]).toBe(false);
  });

  it("stop() during TTS synthesis (audio still null) clears speaking", async () => {
    stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    let resolveSynth: ((b: Blob) => void) | null = null;
    synthesizeSpeechMock.mockImplementation(
      () =>
        new Promise<Blob>((resolve) => {
          resolveSynth = resolve;
        }),
    );

    const done = c.speak("Long synthesis, nothing playing yet.");
    await flush(2);
    expect(states).toContain(true);
    // stop() while the first chunk is still synthesizing: this.audio is null!
    c.stop();
    expect(states[states.length - 1]).toBe(false);
    // Let the in-flight synthesis settle; nothing must flip back on.
    resolveSynth!(new Blob(["wav"]));
    await done;
    expect(states[states.length - 1]).toBe(false);
  });

  it("keeps exactly ONE in-flight TTS request: no double-fetch of the same chunk", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    const asked: string[] = [];
    let lastSignal: AbortSignal | undefined;
    synthesizeSpeechMock.mockImplementation(async (text: string, _v, signal) => {
      asked.push(text);
      lastSignal = signal;
      return new Blob(["wav"]);
    });
    // A long text so speak() splits it into multiple chunks.
    const filler = "Some longer sentence to push past the chunk limit. ";
    const text = `${filler}${filler}${filler}${filler}Last sentence.`;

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
    // Chunk 0's synthesis resolved, so its request is DONE and chunk 1's is
    // the single one in flight: exactly 2 requests, only chunk 0 playing. The
    // old bug fired chunk 0 AND chunk 1 simultaneously, then re-fetched 1.
    expect(asked.length).toBe(2);
    // Mobile audio fix: ONE persistent reused <audio> element backs playback.
    expect(world.audio.length).toBe(1);

    // Drive playback to completion: fire ended on the reused element until
    // speak() settles. No chunk is ever re-fetched.
    let played = 0;
    for (let guard = 0; guard < 24 && !doneSettled; guard++) {
      if (played < asked.length) {
        world.audio[0]!.emit("ended");
        played++;
      }
      await flush();
    }
    await done;
    expect(doneSettled).toBe(true);
    // Every chunk synthesized exactly ONCE: one request per played chunk, all
    // distinct texts (the old double-fetch re-requested the same chunk).
    expect(asked.length).toBe(played);
    expect(new Set(asked).size).toBe(asked.length);
    expect(asked.length).toBeGreaterThanOrEqual(2);
    expect(lastSignal).toBeInstanceOf(AbortSignal);
    // All chunks played through the SAME persistent element, each time
    // pointed at its own blob URL.
    expect(world.audio.length).toBe(1);
    expect(world.lastSrc(0)).toBe("blob:fake-1");
  });

  it("barge-in (stop mid-playback) aborts the next chunk's request and clears state", async () => {
    const world = stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    synthesizeSpeechMock.mockImplementation(async () => new Blob(["wav"]));
    const filler = "Some longer sentence to push past the chunk limit. ";
    const text = `${filler}${filler}${filler}${filler}Last sentence.`;

    const done = c.speak(text);
    await flush();
    expect(states).toContain(true);
    // One persistent reused element carries every chunk.
    expect(world.audio.length).toBe(1);
    // Chunk 0 finished; chunk 1 now plays on the SAME element.
    world.audio[0]!.emit("ended");
    await flush(2);
    expect(world.audio.length).toBe(1);
    // Barge-in mid-playback of chunk 1.
    c.stop();
    expect(states[states.length - 1]).toBe(false);
    await done;
    // No stuck state afterwards.
    expect(states[states.length - 1]).toBe(false);
    expect(states.filter((x) => x === true).length).toBe(1);
  });

  it("summarize:true falls back to a SINGLE TTS request when /summarize is unavailable (404)", async () => {
    const world = stubAudioWorld();
    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    summarizeSpeechMock.mockRejectedValueOnce(new VoiceApiError(404, "Not Found"));
    const calls: Array<{ text: string; voice?: string; summarize?: boolean }> = [];
    synthesizeSpeechMock.mockImplementation(async (text, voice, _signal, opts) => {
      calls.push({ text, voice, summarize: opts?.summarize });
      return new Blob(["wav"]);
    });

    const longTechnical =
      "## Build Report\n" +
      "Updated `cmd/workbench-server/voice.go` and verified 14 tests.\n" +
      "```go\n" +
      "func summarize() { /* " + "x".repeat(1200) + " */ }\n" +
      "```\n" +
      "All checks passed across 6 packages. ".repeat(30);

    const done = c.speak(longTechnical, "af_heart", { summarize: true });
    await flush();
    // Exactly ONE request — never pre-chunked into 6 separate summarize calls.
    expect(calls).toHaveLength(1);
    expect(calls[0]!.summarize).toBe(true);
    expect(calls[0]!.voice).toBe("af_heart");
    expect(calls[0]!.text).toContain("## Build Report");
    expect(calls[0]!.text).toContain("cmd/workbench-server/voice.go");
    expect(world.audio).toHaveLength(1);

    world.audio[0]!.emit("ended");
    await done;
    expect(states[states.length - 1]).toBe(false);
  });

  it("summarize:false (manual verbatim playback) chunks full text and never passes summarize:true", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    const calls: Array<{ text: string; summarize?: boolean }> = [];
    synthesizeSpeechMock.mockImplementation(async (text, _voice, _signal, opts) => {
      calls.push({ text, summarize: opts?.summarize });
      return new Blob(["wav"]);
    });

    const filler = "Some longer sentence to push past the chunk limit. ";
    const text = `${filler}${filler}${filler}${filler}Last sentence.`;

    let settled = false;
    const done = c.speak(text, "tara", { summarize: false });
    done.then(() => {
      settled = true;
    });
    await flush();
    let played = 0;
    for (let guard = 0; guard < 24 && !settled; guard++) {
      if (played < calls.length) {
        world.audio[0]!.emit("ended");
        played++;
      }
      await flush();
    }
    await done;
    expect(calls.length).toBeGreaterThanOrEqual(2);
    for (const call of calls) {
      expect(call.summarize).toBeUndefined();
    }
  });
});

describe("VoiceRecorderController half-duplex echo protection and VAD", () => {
  it("requests echoCancellation, noiseSuppression, and autoGainControl for both PTT and hands-free", async () => {
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();

    await rec.startRecording();
    expect(mic.getUserMedia).toHaveBeenCalledWith({
      audio: VOICE_AUDIO_CONSTRAINTS,
    });
    expect(VOICE_AUDIO_CONSTRAINTS).toEqual({
      echoCancellation: true,
      noiseSuppression: true,
      autoGainControl: true,
    });
    await rec.stopRecording();

    await rec.startHandsFreeCall({ onUtteranceBlob: () => undefined });
    expect(mic.getUserMedia).toHaveBeenLastCalledWith({
      audio: VOICE_AUDIO_CONSTRAINTS,
    });
    rec.stopHandsFreeCall();
  });

  it("suspends VAD during TTS playback and post-playback cooldown, then resumes for the next spoken turn", async () => {
    vi.useFakeTimers();
    const world = stubAudioWorld();
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();

    let speaking = false;
    const player = trackPlayer(
      new VoicePlaybackController((next) => {
        speaking = next;
        rec.setPlaybackActive(next);
      }),
    );
    synthesizeSpeechMock.mockImplementation(async () => new Blob(["wav"]));

    const speechStarts = vi.fn();
    const blobs: Blob[] = [];
    await rec.startHandsFreeCall({
      isPlaybackActive: () => speaking,
      onSpeechStart: speechStarts,
      onUtteranceBlob: (b) => blobs.push(b),
    });

    // Assistant starts synthesizing & playing TTS ("Loud and clear...").
    const speakDone = player.speak("Loud and clear. Here is the full 11 second response.");
    await flush();
    expect(speaking).toBe(true);
    expect(world.audio).toHaveLength(1);

    // Speaker echo hits the mic loudly for 1.5s while TTS is speaking:
    // must NOT cut off playback or upload an echo clip.
    mic.setMicLevel(0.12);
    await vi.advanceTimersByTimeAsync(1500);
    expect(speaking).toBe(true);
    expect(speechStarts).not.toHaveBeenCalled();
    expect(blobs).toHaveLength(0);

    // TTS finishes naturally; room reverb still hits the mic during the
    // 400ms post-playback cooldown tail -> must remain ignored.
    world.audio[0]!.emit("ended");
    await speakDone;
    expect(speaking).toBe(false);
    await vi.advanceTimersByTimeAsync(DEFAULT_POST_PLAYBACK_COOLDOWN_MS - 80);
    expect(speechStarts).not.toHaveBeenCalled();
    expect(blobs).toHaveLength(0);

    // Once cooldown elapses, silence first, then the operator speaks a real
    // 500ms turn and stops for the 1350ms silence window.
    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(120);
    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(500);
    expect(speechStarts).toHaveBeenCalledTimes(1);

    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 40);
    expect(blobs).toHaveLength(1);

    rec.stopHandsFreeCall();
  });

  it("allows explicit manual stop() to interrupt TTS immediately without waiting for VAD", async () => {
    vi.useFakeTimers();
    const world = stubAudioWorld();
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();

    let speaking = false;
    const player = trackPlayer(
      new VoicePlaybackController((next) => {
        speaking = next;
        rec.setPlaybackActive(next);
      }),
    );
    synthesizeSpeechMock.mockImplementation(async () => new Blob(["wav"]));

    const blobs: Blob[] = [];
    await rec.startHandsFreeCall({
      isPlaybackActive: () => speaking,
      onUtteranceBlob: (b) => blobs.push(b),
    });

    const speakDone = player.speak("Long assistant reply that the operator wants to interrupt.");
    await flush();
    expect(speaking).toBe(true);
    expect(world.audio).toHaveLength(1);

    // Speaker echo is present, then operator clicks Stop -> immediate interrupt!
    mic.setMicLevel(0.09);
    await vi.advanceTimersByTimeAsync(400);
    expect(speaking).toBe(true);

    player.stop();
    await speakDone;
    expect(speaking).toBe(false);
    expect(blobs).toHaveLength(0);

    // After the post-playback cooldown elapses, the operator's next turn is captured.
    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(DEFAULT_POST_PLAYBACK_COOLDOWN_MS + 40);
    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(500);
    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 40);
    expect(blobs).toHaveLength(1);

    rec.stopHandsFreeCall();
  });

  it("tightens the end-of-speech tail to 850ms while a 700ms mid-sentence pause still keeps the utterance open", async () => {
    vi.useFakeTimers();
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();
    const blobs: Blob[] = [];

    // Kit live catch: the old >=1200ms tail shaved ~400-650ms off every turn.
    expect(DEFAULT_HANDS_FREE_SILENCE_MS).toBe(850);
    await rec.startHandsFreeCall({
      onUtteranceBlob: (b) => blobs.push(b),
    });

    // First clause (480ms), then a 700ms thinking pause, then second clause (480ms).
    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(480);
    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(700);
    // Must still be one open utterance (700ms < 850ms floor).
    expect(blobs).toHaveLength(0);

    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(480);
    mic.setMicLevel(0);
    // 840ms of trailing silence: still under the 850ms tail.
    await vi.advanceTimersByTimeAsync(840);
    expect(blobs).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(40);
    expect(blobs).toHaveLength(1);

    rec.stopHandsFreeCall();
  });

  it("adaptive noise floor: a sub-threshold ambient hum keeps the effective threshold high so a noise-driven segment still finalizes on silence", async () => {
    vi.useFakeTimers();
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();
    const blobs: Blob[] = [];

    // Ambient hum at 0.018 sits just under the static 0.022 threshold, so it
    // folds into the adaptive floor while idle (fast-rise 0.2/tick) instead
    // of pinning lastSpeechAt forever. After the floor rises, the effective
    // threshold (floor * ADAPTIVE_SPEECH_MULTIPLIER) stays above the hum, so
    // a segment that opened on a loud blip still sees "silence" and closes.
    mic.setMicLevel(0.018);
    await rec.startHandsFreeCall({
      onUtteranceBlob: (b) => blobs.push(b),
    });
    // Idle: let the floor adapt toward 0.018.
    await vi.advanceTimersByTimeAsync(1000);
    expect(blobs).toHaveLength(0);

    // A loud blip opens a segment; then back to the hum only.
    mic.setMicLevel(0.09);
    await vi.advanceTimersByTimeAsync(300);
    mic.setMicLevel(0.018);
    // With the raised floor the hum reads as silence: the 850ms tail must
    // finalize the segment even though the hum is continuously "voiced"
    // relative to the static threshold.
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 120);
    expect(blobs).toHaveLength(1);

    rec.stopHandsFreeCall();
  });

  it("maxUtteranceMs safety cutoff ALWAYS finalizes a stuck segment even when speech never pauses", async () => {
    vi.useFakeTimers();
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();
    const blobs: Blob[] = [];

    await rec.startHandsFreeCall({
      onUtteranceBlob: (b) => blobs.push(b),
      maxUtteranceMs: 1000,
    });
    // Continuous speech with zero silence: the segment must still finalize at
    // maxUtteranceMs instead of hanging (stuck-segment live catch).
    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(1400);
    expect(blobs).toHaveLength(1);

    // Default cutoff constant is sane.
    expect(DEFAULT_MAX_UTTERANCE_MS).toBe(25_000);

    rec.stopHandsFreeCall();
  });

  it("delivers crisp short replies (~200-240ms) while dropping <=120ms clicks and tiny clips", async () => {
    vi.useFakeTimers();
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();
    const blobs: Blob[] = [];

    await rec.startHandsFreeCall({
      onUtteranceBlob: (b) => blobs.push(b),
    });

    // Brief <= 120ms click/knock (< 180ms minSpeechMs), followed by silence timeout.
    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(120);
    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 100);
    expect(blobs).toHaveLength(0);

    // Crisp 1-syllable reply ("Yes." / "No." / "Stop.") lasting ~200-240ms.
    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(240);
    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 100);
    expect(blobs).toHaveLength(1);

    // Long enough duration, but tiny < 1024B header-only blob.
    mic.setChunkBytes(400);
    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(500);
    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 100);
    expect(blobs).toHaveLength(1);

    rec.stopHandsFreeCall();
  });

  it("never leaks an aborted hands-free segment when stopHandsFreeCall() is immediately followed by startRecording() with async MediaRecorder.onstop", async () => {
    vi.useFakeTimers();
    const mic = stubMicWorld({ asyncStop: true });
    const rec = new VoiceRecorderController();
    const blobs: Blob[] = [];

    await rec.startHandsFreeCall({
      onUtteranceBlob: (b) => blobs.push(b),
    });

    // Operator is mid-utterance (500ms > minSpeechMs), then immediately clicks
    // Dictate: endCall() -> stopHandsFreeCall(), then startDictate() -> startRecording().
    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(500);

    rec.stopHandsFreeCall();
    await rec.startRecording();
    // Flush the deferred async MediaRecorder.onstop from the aborted hands-free segment.
    await flush();

    expect(blobs).toHaveLength(0);
    await rec.stopRecording();
  });
});

// Test-local registry so afterEach can dispose every controller this file
// created (the module keeps its own private livePlayers set for the real app).
const livePlaybackControllers = new Set<VoicePlaybackController>();
const trackPlayer = <T extends VoicePlaybackController>(c: T): T => {
  livePlaybackControllers.add(c);
  return c;
};

describe("VoicePlaybackController mobile audio unlock + element reuse", () => {
  it("unlock() primes the persistent element with the silent WAV inside a gesture", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());

    // unlock() runs synchronously inside the tap: it creates the persistent
    // element and points it at the 44-byte silent WAV data URI.
    c.unlock();
    expect(world.audio.length).toBe(1);
    expect(world.lastSrc(0)).toBe(SILENT_WAV_DATA_URI);
    // The silent clip stays paused so the next TTS chunk is the only audio.
    await flush();
    expect(c["primed"]).toBe(true);

    c.dispose();
  });

  it("playChunk reuses the SAME persistent element across consecutive chunks", async () => {
    const world = stubAudioWorld();
    const c = trackPlayer(new VoicePlaybackController());
    synthesizeSpeechMock.mockImplementation(async () => new Blob(["wav"]));
    const filler = "Some longer sentence to push past the chunk limit. ";
    const text = `${filler}${filler}${filler}${filler}Last sentence.`;

    let settled = false;
    const done = c.speak(text);
    done.then(() => {
      settled = true;
    });
    await flush();
    // Exactly ONE <audio> element exists after unlock-less playback starts:
    // the persistent element is created once and reused for every chunk.
    expect(world.audio.length).toBe(1);

    let played = 0;
    for (let guard = 0; guard < 24 && !settled; guard++) {
      if (played < 3) {
        world.audio[0]!.emit("ended");
        played++;
      }
      await flush();
    }
    await done;
    // Still the same single element for all chunks.
    expect(world.audio.length).toBe(1);
    // Each chunk re-pointed the SAME element at its own blob URL (load + play).
    expect(world.lastSrc(0)).toContain("blob:");
    c.dispose();
  });

  it("unlockVoicePlayback() primes every live controller from one user gesture", () => {
    const world = stubAudioWorld();
    const a = trackPlayer(new VoicePlaybackController());
    const b = trackPlayer(new VoicePlaybackController());

    unlockVoicePlayback();
    expect(world.audio.length).toBe(2);
    expect(world.lastSrc(0)).toBe(SILENT_WAV_DATA_URI);
    expect(world.lastSrc(1)).toBe(SILENT_WAV_DATA_URI);

    a.dispose();
    b.dispose();
  });

  it("synthesizes and plays 3+ chunks in exact order without skipping or duplicating", async () => {
    const world = stubAudioWorld();
    const synthesized: string[] = [];
    const synthMock = vi.mocked(synthesizeSpeech);
    synthMock.mockReset();
    synthMock.mockImplementation(async (chunkText) => {
      synthesized.push(chunkText);
      return new Blob([chunkText], { type: "audio/mpeg" });
    });

    const states: boolean[] = [];
    const c = trackPlayer(new VoicePlaybackController((s) => states.push(s)));
    // 3 distinct sentences (~140 chars each <= 180 Orpheus budget, combined > 180)
    // so splitSpeechChunks yields exactly 3 chunks.
    const s1 = "Alpha sentence one " + "word ".repeat(22) + "end.";
    const s2 = "Beta sentence two " + "word ".repeat(22) + "end.";
    const s3 = "Gamma sentence three " + "word ".repeat(22) + "end.";
    let settled = false;
    const done = c.speak(`${s1} ${s2} ${s3}`, "tara").finally(() => {
      settled = true;
    });
    await flush();
    for (let guard = 0; guard < 30 && !settled; guard++) {
      if (world.audio.length > 0) {
        world.audio[0]!.emit("ended");
      }
      await flush();
    }
    await done;
    expect(synthesized.length).toBe(3);
    expect(synthesized[0]).toContain("Alpha sentence one");
    expect(synthesized[1]).toContain("Beta sentence two");
    expect(synthesized[2]).toContain("Gamma sentence three");
    // Speaking stayed continuously true across all 3 chunks (zero false gap).
    expect(states).toEqual([true, false]);
    c.dispose();
  });
});

describe("stripMarkdownForSpeech", () => {
  it("removes think blocks (case-insensitive, multiline)", () => {
    const raw =
      "Hello!\n<THINK>\nlet me consider\nseveral things\n</think>\nThe answer is 42.";
    const out = stripMarkdownForSpeech(raw);
    expect(out).not.toMatch(/think/i);
    expect(out).not.toContain("consider");
    expect(out).toContain("Hello!");
    expect(out).toContain("The answer is 42.");
  });

  it("replaces fenced code blocks with a spoken placeholder", () => {
    const raw = "Run this:\n```python\nfor i in range(3):\n    print(i)\n```\nDone.";
    const out = stripMarkdownForSpeech(raw);
    expect(out).not.toContain("range(3)");
    expect(out).not.toContain("```");
    expect(out).toContain("code block omitted");
    expect(out).toContain("Run this:");
    expect(out).toContain("Done.");
  });

  it("handles an unterminated code fence", () => {
    const out = stripMarkdownForSpeech("before\n```js\nconst x = 1;");
    expect(out).not.toContain("const x");
    expect(out).toContain("before");
  });

  it("unwraps markdown links, keeping the label", () => {
    const out = stripMarkdownForSpeech("See [the docs](https://example.com/docs) now.");
    expect(out).toBe("See the docs now.");
  });

  it("drops bare URLs", () => {
    const out = stripMarkdownForSpeech("Go to https://example.com/a/b for more.");
    expect(out).not.toContain("example.com");
    expect(out).toContain("Go to");
  });

  it("strips headings, bullets, blockquotes and inline markup", () => {
    const raw = [
      "# Title",
      "## Section",
      "> quoted **bold** text",
      "- item one",
      "* item two",
      "1. numbered item",
      "Use `npm run build` carefully.",
    ].join("\n");
    const out = stripMarkdownForSpeech(raw);
    expect(out).not.toMatch(/^#/m);
    expect(out).not.toContain("**");
    expect(out).not.toContain("`");
    expect(out).not.toContain(">");
    expect(out).toContain("Title");
    expect(out).toContain("item one");
    expect(out).toContain("npm run build");
  });

  it("collapses whitespace", () => {
    const out = stripMarkdownForSpeech("a\n\n\n   b\t\tc");
    expect(out).toBe("a b c");
  });

  it("does not truncate short text", () => {
    const short = "Short and simple.";
    expect(stripMarkdownForSpeech(short)).toBe(short);
  });

  it("truncates at a sentence boundary around maxChars", () => {
    const raw = "First sentence here. ".repeat(120); // ~2400 chars
    const out = stripMarkdownForSpeech(raw, 200);
    expect(out.length).toBeLessThanOrEqual(201);
    expect(out).toContain("First sentence here.");
    // Ends on a clean sentence boundary, not mid-word.
    expect(out.endsWith(".")).toBe(true);
    expect(out.endsWith("here.")).toBe(true);
  });

  it("falls back to a word boundary when there are no sentence ends", () => {
    const raw = "word ".repeat(400);
    const out = stripMarkdownForSpeech(raw, 100);
    expect(out.length).toBeLessThanOrEqual(100);
    expect(out.endsWith("word")).toBe(true);
  });

  it("defaults maxChars to 1200", () => {
    const raw = "Sentence one. ".repeat(300);
    const out = stripMarkdownForSpeech(raw);
    expect(out.length).toBeLessThanOrEqual(1201);
  });

  it("strips markdown tables down to their cell text", () => {
    const raw = [
      "| voice | engine |",
      "| --- | --- |",
      "| tara | orpheus |",
      "| af_alloy | kokoro |",
    ].join("\n");
    const out = stripMarkdownForSpeech(raw);
    expect(out).not.toContain("|");
    expect(out).not.toMatch(/---/);
    expect(out).toContain("tara");
    expect(out).toContain("af_alloy");
  });

  it("speaks hash-numbers as 'number N' and drops stray hashes", () => {
    expect(stripMarkdownForSpeech("Issue #132 is fixed.")).toContain(
      "number 132",
    );
    expect(stripMarkdownForSpeech("C# is sharp")).toBe("C is sharp");
  });

  it("strips emoji and other non-speech pictographs", () => {
    const out = stripMarkdownForSpeech("Great work! 🎉🚀 Done ✅");
    expect(out).toBe("Great work! Done");
  });

  it("normalizes em-dashes into short pauses", () => {
    const out = stripMarkdownForSpeech("The fix — deployed now");
    expect(out).not.toContain("—");
    expect(out).toContain("The fix, deployed now");
  });
});

describe("splitSpeechChunks", () => {
  it("keeps short text as a single chunk", () => {
    const out = splitSpeechChunks("Hello, I'm Tara. Ready when you are.", 200);
    expect(out).toEqual(["Hello, I'm Tara. Ready when you are."]);
  });

  it("splits multi-sentence text on sentence boundaries", () => {
    const text =
      "First sentence is here. Second sentence follows. And a third wraps up.";
    const out = splitSpeechChunks(text, 60);
    expect(out.length).toBeGreaterThan(1);
    for (const chunk of out) {
      expect(chunk.length).toBeLessThanOrEqual(60);
    }
    expect(out.join(" ")).toContain("First sentence is here.");
  });

  it("combines short adjacent sentences while they fit", () => {
    const out = splitSpeechChunks("Hi. There.", 200);
    expect(out).toEqual(["Hi. There."]);
  });

  it("never exceeds maxChunkChars for an oversized single sentence", () => {
    const long = "word ".repeat(200).trim() + ". trailing."; // ~1000-char sentence
    const out = splitSpeechChunks(long, 200);
    expect(out.length).toBeGreaterThan(1);
    for (const chunk of out) {
      expect(chunk.length).toBeLessThanOrEqual(200);
    }
  });

  it("hard-splits an oversized sentence on comma boundaries first", () => {
    const clause = "alpha, beta, ";
    const long = clause.repeat(40).trim(); // ~519 chars of comma clauses
    const out = splitSpeechChunks(long, 100);
    for (const chunk of out) {
      expect(chunk.length).toBeLessThanOrEqual(100);
    }
    expect(out.join(" ")).toContain("alpha");
  });

  it("drops empty and punctuation-only input", () => {
    expect(splitSpeechChunks("", 200)).toEqual([]);
    expect(splitSpeechChunks("   ", 200)).toEqual([]);
    expect(splitSpeechChunks("... !!! ???", 200)).toEqual([]);
  });

  it("preserves every speakable word in order", () => {
    const text =
      "The patrol is complete. All systems nominal. Disk usage at 62 percent. Nothing actionable found tonight.";
    const out = splitSpeechChunks(text, 40);
    const rejoined = out.join(" ");
    for (const word of [
      "patrol",
      "nominal",
      "62",
      "actionable",
      "tonight",
    ]) {
      expect(rejoined).toContain(word);
    }
    expect(rejoined.indexOf("patrol")).toBeLessThan(rejoined.indexOf("nominal"));
    expect(rejoined.indexOf("nominal")).toBeLessThan(rejoined.indexOf("tonight"));
  });
});

describe("speechChunkLimit (engine-aware TTS chunking)", () => {
  it("uses the larger Kokoro budget for Kokoro voices (two-letter language prefix)", () => {
    expect(speechChunkLimit("af_heart")).toBe(380);
    expect(speechChunkLimit("am_fenrir")).toBe(380);
    expect(speechChunkLimit("bf_emma")).toBe(380);
  });

  it("keeps the conservative budget for Orpheus voices and unknown voices", () => {
    expect(speechChunkLimit("tara")).toBe(180);
    expect(speechChunkLimit("leo")).toBe(180);
    expect(speechChunkLimit("")).toBe(180);
    expect(speechChunkLimit(undefined)).toBe(180);
  });
});

describe("computeRmsLevel", () => {
  it("returns 0 for silence and for empty input", () => {
    expect(computeRmsLevel(new Float32Array(0))).toBe(0);
    expect(computeRmsLevel(new Float32Array(64))).toBe(0);
  });

  it("matches the root-mean-square of a known signal", () => {
    // 0.5, -0.5, 0.5, -0.5 → rms = 0.5
    const samples = new Float32Array([0.5, -0.5, 0.5, -0.5]);
    expect(computeRmsLevel(samples)).toBeCloseTo(0.5, 6);
  });

  it("scales with amplitude", () => {
    const quiet = new Float32Array([0.01, -0.01]);
    const loud = new Float32Array([0.3, -0.3]);
    expect(computeRmsLevel(loud)).toBeGreaterThan(computeRmsLevel(quiet));
    expect(computeRmsLevel(loud)).toBeCloseTo(0.3, 6);
  });

  it("is symmetric about sign (energy, not voltage)", () => {
    const a = new Float32Array([0.2, -0.4, 0.1]);
    const b = new Float32Array([-0.2, 0.4, -0.1]);
    expect(computeRmsLevel(a)).toBeCloseTo(computeRmsLevel(b), 6);
  });
});

describe("auto-speak preference helpers", () => {
  // Node has no localStorage in Vitest's default environment; the helpers
  // must degrade to the documented defaults instead of throwing.
  it("loadAutoSpeakPreference defaults to false without localStorage", () => {
    expect(loadAutoSpeakPreference()).toBe(false);
  });

  it("saveAutoSpeakPreference does not throw without localStorage", () => {
    expect(() => saveAutoSpeakPreference(true)).not.toThrow();
    expect(() => saveAutoSpeakPreference(false)).not.toThrow();
  });

  it("round-trips through a stubbed localStorage", () => {
    const store = new Map<string, string>();
    (globalThis as { window?: unknown }).window = {
      localStorage: {
        getItem: (k: string) => store.get(k) ?? null,
        setItem: (k: string, v: string) => store.set(k, v),
      },
    };
    try {
      expect(loadAutoSpeakPreference()).toBe(false); // unset → default false
      saveAutoSpeakPreference(true);
      expect(loadAutoSpeakPreference()).toBe(true);
      saveAutoSpeakPreference(false);
      expect(loadAutoSpeakPreference()).toBe(false);
      expect(store.get("wb.voice.autoSpeak")).toBe("false");
    } finally {
      delete (globalThis as { window?: unknown }).window;
    }
  });
});

describe("voice summarize preference helpers", () => {
  it("loadVoiceSummarizePref defaults to true without localStorage", () => {
    expect(loadVoiceSummarizePref()).toBe(true);
  });

  it("saveVoiceSummarizePref does not throw without localStorage", () => {
    expect(() => saveVoiceSummarizePref(false)).not.toThrow();
    expect(() => saveVoiceSummarizePref(true)).not.toThrow();
  });

  it("round-trips through a stubbed localStorage (default true)", () => {
    const store = new Map<string, string>();
    (globalThis as { window?: unknown }).window = {
      localStorage: {
        getItem: (k: string) => store.get(k) ?? null,
        setItem: (k: string, v: string) => store.set(k, v),
      },
    };
    try {
      expect(loadVoiceSummarizePref()).toBe(true); // unset → default true
      saveVoiceSummarizePref(false);
      expect(loadVoiceSummarizePref()).toBe(false);
      expect(store.get("wb.voice.summarize")).toBe("false");
      saveVoiceSummarizePref(true);
      expect(loadVoiceSummarizePref()).toBe(true);
      expect(store.get("wb.voice.summarize")).toBe("true");
    } finally {
      delete (globalThis as { window?: unknown }).window;
    }
  });
});

describe("preferred voice helpers", () => {
  it("loadPreferredVoice returns empty string without localStorage", () => {
    expect(loadPreferredVoice("wb.voice.chatVoice")).toBe("");
  });

  it("savePreferredVoice does not throw without localStorage", () => {
    expect(() => savePreferredVoice("wb.voice.chatVoice", "tara")).not.toThrow();
  });

  it("round-trips a voice id through a stubbed localStorage", () => {
    const store = new Map<string, string>();
    (globalThis as { window?: unknown }).window = {
      localStorage: {
        getItem: (k: string) => store.get(k) ?? null,
        setItem: (k: string, v: string) => store.set(k, v),
      },
    };
    try {
      expect(loadPreferredVoice("wb.voice.chatVoice")).toBe("");
      savePreferredVoice("wb.voice.chatVoice", "leo");
      expect(loadPreferredVoice("wb.voice.chatVoice")).toBe("leo");
      savePreferredVoice("wb.voice.chatVoice", "");
      expect(loadPreferredVoice("wb.voice.chatVoice")).toBe("");
    } finally {
      delete (globalThis as { window?: unknown }).window;
    }
  });
});

describe("AutoSpeakTracker", () => {
  const msg = (id: string, role: string, text: string): AutoSpeakMessageLike => ({
    id,
    role,
    text,
  });

  it("does not prematurely seed while the thread is unloaded", () => {
    const t = new AutoSpeakTracker();
    // loaded:false returns null and does NOT seed threadId, so the first
    // loaded call still performs the silent seed pass.
    expect(
      t.observe("t1", false, [msg("m1", "assistant", "history")], true),
    ).toBeNull();
    expect(
      t.observe("t1", true, [msg("m1", "assistant", "history")], true),
    ).toBeNull();
    // And a reply arriving after that seed is still spoken.
    expect(
      t.observe(
        "t1",
        true,
        [msg("m1", "assistant", "history"), msg("m2", "assistant", "fresh")],
        true,
      ),
    ).toBe("fresh");
  });

  it("seeds history on first loaded pass and returns null", () => {
    const t = new AutoSpeakTracker();
    const out = t.observe(
      "t1",
      true,
      [msg("m1", "user", "hi"), msg("m2", "assistant", "hello")],
      true,
    );
    expect(out).toBeNull();
  });

  it("speaks a new assistant reply once, then null on the same list", () => {
    const t = new AutoSpeakTracker();
    const history = [msg("m1", "assistant", "history")];
    expect(t.observe("t1", true, history, true)).toBeNull();
    const withNew = [...history, msg("m2", "assistant", "fresh reply")];
    expect(t.observe("t1", true, withNew, true)).toBe("fresh reply");
    // Same list again: m2 is already seen → no replay.
    expect(t.observe("t1", true, withNew, true)).toBeNull();
  });

  it("marks messages seen while autoSpeak is off and never replays them when flipped on", () => {
    const t = new AutoSpeakTracker();
    const history = [msg("m1", "assistant", "history")];
    expect(t.observe("t1", true, history, false)).toBeNull();
    // Reply arrives while auto-speak is disabled.
    const withNew = [...history, msg("m2", "assistant", "missed reply")];
    expect(t.observe("t1", true, withNew, false)).toBeNull();
    // Flipping autoSpeak on must NOT replay the older reply...
    expect(t.observe("t1", true, withNew, true)).toBeNull();
    // ...but the NEXT reply after flipping on IS spoken.
    const withNext = [...withNew, msg("m3", "assistant", "caught reply")];
    expect(t.observe("t1", true, withNext, true)).toBe("caught reply");
  });

  it("re-seeds on thread switch without speaking the new thread's history", () => {
    const t = new AutoSpeakTracker();
    expect(
      t.observe("t1", true, [msg("a1", "assistant", "one")], true),
    ).toBeNull();
    expect(
      t.observe(
        "t1",
        true,
        [msg("a1", "assistant", "one"), msg("a2", "assistant", "two")],
        true,
      ),
    ).toBe("two");
    // Switch to another thread: its history is seeded silently.
    expect(
      t.observe("t2", true, [msg("b1", "assistant", "history b")], true),
    ).toBeNull();
    // Only genuinely new messages on t2 are spoken.
    expect(
      t.observe(
        "t2",
        true,
        [msg("b1", "assistant", "history b"), msg("b2", "assistant", "new b")],
        true,
      ),
    ).toBe("new b");
    // Going back to t1 re-seeds t1's now-known history (no replay of "two").
    expect(
      t.observe(
        "t1",
        true,
        [msg("a1", "assistant", "one"), msg("a2", "assistant", "two")],
        true,
      ),
    ).toBeNull();
  });

  it("does not mark an empty-text assistant placeholder spoken until text arrives", () => {
    const t = new AutoSpeakTracker();
    expect(
      t.observe("t1", true, [msg("m1", "assistant", "history")], true),
    ).toBeNull();
    // Streaming placeholder with empty text arrives first.
    expect(
      t.observe(
        "t1",
        true,
        [msg("m1", "assistant", "history"), msg("m2", "assistant", "")],
        true,
      ),
    ).toBeNull();
    // The placeholder's text lands in the next update: it must be spoken.
    expect(
      t.observe(
        "t1",
        true,
        [msg("m1", "assistant", "history"), msg("m2", "assistant", "streamed in")],
        true,
      ),
    ).toBe("streamed in");
    // And is not replayed afterwards.
    expect(
      t.observe(
        "t1",
        true,
        [msg("m1", "assistant", "history"), msg("m2", "assistant", "streamed in")],
        true,
      ),
    ).toBeNull();
  });

  it("reset() clears all state so a fresh seed pass happens", () => {
    const t = new AutoSpeakTracker();
    expect(
      t.observe("t1", true, [msg("m1", "assistant", "history")], true),
    ).toBeNull();
    t.reset();
    // After reset, "t1" is treated as new again: seeded silently.
    expect(
      t.observe("t1", true, [msg("m1", "assistant", "history")], true),
    ).toBeNull();
    expect(
      t.observe(
        "t1",
        true,
        [msg("m1", "assistant", "history"), msg("m9", "assistant", "again")],
        true,
      ),
    ).toBe("again");
  });
});

describe("iOS Safari audio compatibility & mobile voice CSS", () => {
  it("pickMimeType prefers opus webm and falls back to audio/mp4 on iOS Safari", () => {
    expect(pickMimeType((m) => m === "audio/webm;codecs=opus")).toBe(
      "audio/webm;codecs=opus",
    );
    expect(pickMimeType((m) => m === "audio/mp4;codecs=mp4a.40.2" || m === "audio/mp4")).toBe(
      "audio/mp4;codecs=mp4a.40.2",
    );
    expect(pickMimeType((m) => m === "audio/mp4")).toBe("audio/mp4");
    expect(pickMimeType(() => false)).toBeUndefined();
    expect(pickMimeType(undefined)).toBeUndefined();
  });

  it("maps audio MIME types to proper upload extensions and filenames", () => {
    expect(audioExtensionForMime("audio/mp4")).toBe("mp4");
    expect(audioExtensionForMime("audio/mp4;codecs=mp4a.40.2")).toBe("mp4");
    expect(audioExtensionForMime("audio/x-m4a")).toBe("m4a");
    expect(audioExtensionForMime("audio/webm;codecs=opus")).toBe("webm");
    expect(audioExtensionForMime("")).toBe("webm");

    expect(audioFilenameForBlob(new Blob(["x"], { type: "audio/mp4" }), "dictation")).toBe(
      "dictation.mp4",
    );
    expect(
      audioFilenameForBlob(new Blob(["x"], { type: "audio/webm;codecs=opus" }), "call-utterance"),
    ).toBe("call-utterance.webm");
  });

  it("preserves audio/mp4 MIME type when MediaRecorder emits MP4 on iOS Safari", async () => {
    const g = globalThis as unknown as Record<string, unknown>;
    const trackStop = vi.fn();
    g.navigator = {
      mediaDevices: {
        getUserMedia: vi.fn(async () => ({ getTracks: () => [{ stop: trackStop }] })),
      },
    };
    class SafariMediaRecorder {
      static isTypeSupported = (m: string) => m === "audio/mp4";
      state: "inactive" | "recording" = "inactive";
      mimeType = "audio/mp4";
      ondataavailable: ((ev: { data: Blob }) => void) | null = null;
      onstop: (() => void) | null = null;
      start(): void {
        this.state = "recording";
      }
      stop(): void {
        this.state = "inactive";
        this.ondataavailable?.({ data: new Blob([new Uint8Array(1024)], { type: "audio/mp4" }) });
        this.onstop?.();
      }
    }
    g.MediaRecorder = SafariMediaRecorder;

    const rec = new VoiceRecorderController();
    await rec.startRecording();
    const blob = await rec.stopRecording();
    expect(blob).not.toBeNull();
    expect(blob!.type).toBe("audio/mp4");
    expect(audioFilenameForBlob(blob!, "dictation")).toBe("dictation.mp4");
    expect(trackStop).toHaveBeenCalled();
  });

  it("voiceControls.css has zero hardcoded hex/rgb colors and includes mobile/coarse rules", () => {
    expect(VOICE_CONTROLS_CSS).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
    expect(VOICE_CONTROLS_CSS).not.toMatch(/\brgba?\(/i);
    expect(VOICE_CONTROLS_CSS).toContain("@media (max-width: 720px)");
    expect(VOICE_CONTROLS_CSS).toContain("@media (pointer: coarse)");
  });

  it("index.html and manifest.webmanifest declare PWA metadata cleanly", () => {
    expect(INDEX_HTML).toContain("viewport-fit=cover");
    expect(INDEX_HTML).toContain('rel="manifest" href="/manifest.webmanifest"');
    expect(INDEX_HTML).toContain('rel="apple-touch-icon" href="/apple-touch-icon.png"');
    expect(INDEX_HTML).toContain('name="apple-mobile-web-app-capable" content="yes"');
    const manifest = JSON.parse(MANIFEST_RAW) as {
      display: string;
      short_name: string;
      icons: Array<{ src: string; sizes: string; type: string }>;
    };
    expect(manifest.display).toBe("standalone");
    expect(manifest.short_name).toBe("Workbench");
    expect(manifest.icons.map((i) => i.src)).toEqual(["/icon-192.png", "/icon-512.png"]);
  });
});
// --- shared voice-status probe ------------------------------------------------
// Dedup across mounted <VoiceControls /> instances + offline recovery: a
// a returning voice server must heal the UI on window focus and on the 45s interval
// without a full page reload.

function stubFocusWorld() {
  const g = globalThis as unknown as Record<string, unknown>;
  const focusListeners: Array<() => void> = [];
  g.window = {
    addEventListener: (name: string, cb: () => void) => {
      if (name === "focus") focusListeners.push(cb);
    },
    removeEventListener: () => {
      // recovery listeners are torn down with the store
    },
    localStorage: { getItem: () => null, setItem: () => undefined },
  };
  return focusListeners;
}

describe("shared voice-status probe", () => {
  afterEach(() => {
    __resetSharedVoiceProbe();
    fetchVoiceStatusMock.mockReset();
    // Drop the stubbed window too, so a later `typeof window === "undefined"`
    // recovery test is not fooled by a stale stub from this one.
    const g = globalThis as unknown as Record<string, unknown>;
    delete g.window;
  });

  it("dedupes concurrent probes into a single fetch", async () => {
    fetchVoiceStatusMock.mockResolvedValue({ available: true });
    const probe = getSharedVoiceProbe();
    const [a, b] = await Promise.all([probe.probe(), probe.probe()]);
    expect(fetchVoiceStatusMock).toHaveBeenCalledTimes(1);
    expect(a).toEqual({ available: true });
    expect(b).toEqual({ available: true });
    expect(probe.get()).toEqual({ available: true });
  });

  it("caches a failure as null and notifies subscribers", async () => {
    fetchVoiceStatusMock.mockRejectedValue(new Error("offline"));
    const probe = getSharedVoiceProbe();
    const seen: Array<unknown> = [];
    const unsub = probe.subscribe((s) => seen.push(s));
    const result = await probe.probe();
    expect(result).toBeNull();
    expect(probe.get()).toBeNull();
    expect(seen).toEqual([null]);
    unsub();
  });

  it("recovers on window focus and every 45s while offline", async () => {
    vi.useFakeTimers();
    fetchVoiceStatusMock.mockRejectedValueOnce(new Error("offline"));
    fetchVoiceStatusMock.mockResolvedValue({ available: true });
    const focusListeners = stubFocusWorld();
    const probe = getSharedVoiceProbe();
    await probe.probe();
    expect(probe.get()).toBeNull();
    // window focus re-probes and heals the UI without a reload.
    for (const cb of focusListeners) cb();
    await flush();
    expect(fetchVoiceStatusMock).toHaveBeenCalledTimes(2);
    expect(probe.get()).toEqual({ available: true });
    vi.useRealTimers();
  });

  it("re-probes on the 45s interval while offline", async () => {
    vi.useFakeTimers();
    expect(VOICE_STATUS_REPROBE_MS).toBe(45_000);
    fetchVoiceStatusMock.mockRejectedValue(new Error("offline"));
    const probe = getSharedVoiceProbe();
    await probe.probe();
    expect(fetchVoiceStatusMock).toHaveBeenCalledTimes(1);
    // The recovery store needs a window to schedule its timers on.
    const g = globalThis as unknown as Record<string, unknown>;
    g.window = {
      addEventListener: () => {},
      removeEventListener: () => {},
      localStorage: { getItem: () => null, setItem: () => undefined },
    };
    await probe.probe();
    expect(fetchVoiceStatusMock).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(VOICE_STATUS_REPROBE_MS);
    expect(fetchVoiceStatusMock).toHaveBeenCalledTimes(3);
    await vi.advanceTimersByTimeAsync(VOICE_STATUS_REPROBE_MS * 2);
    expect(fetchVoiceStatusMock).toHaveBeenCalledTimes(5);
    vi.useRealTimers();
  });

  it("the singleton is stable across getSharedVoiceProbe calls", () => {
    const first = getSharedVoiceProbe();
    const second = getSharedVoiceProbe();
    expect(first).toBe(second);
    first.dispose();
    __resetSharedVoiceProbe();
    expect(getSharedVoiceProbe()).not.toBe(first);
  });
});
