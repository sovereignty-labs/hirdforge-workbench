// Pure speech formatting, VAD math, preference helpers, and the two browser
// controllers (TTS playback + mic capture). Everything here is safe to import
// in a non-DOM/Node environment: the controllers guard `window`, `Audio`,
// `URL`, and `navigator` at use time, never at module load.

import {
  clampSpeechSpeed,
  fetchVoiceStatus,
  summarizeSpeech,
  synthesizeSpeech,
  type VoiceStatus,
} from "./voiceApi";
import { splitTtsSentences } from "./voiceTtsChunker";

const MAX_SPEECH_CHARS = 1200;

// Sentence-level chunking budget: keep every TTS request small (Kokoro-82M
// 500s past ~510 phonemes) and guard against absurd runaway payloads (> 8,000
// chars / > 24 chunks) so a giant essay cannot talk indefinitely. Kokoro
// voices tolerate longer chunks (fewer round-trips, still well under the
// 510-phoneme limit); Orpheus needs the conservative budget.
const SPEECH_CHUNK_CHARS = 200;
const KOKORO_SPEECH_CHUNK_CHARS = 380;
const ORPHEUS_SPEECH_CHUNK_CHARS = 180;
const MAX_SPEECH_CHUNKS = 24;
const MAX_VERBATIM_SPEECH_CHARS = 8000;
// Texts at or below this length with no technical markdown/URLs/code speak
// straight through sentence-pipelined TTS without a /summarize round-trip.
const SUMMARIZE_MIN_PLAIN_CHARS = 180;

// Wave 36 perceived-latency pass: the FIRST chunk stays short (first sentence,
// up to ~120 chars) so Time-To-First-Audio is as fast as the backend allows.
const FIRST_CHUNK_MAX_CHARS = 120;

// Engine-aware chunk budget: Kokoro-82M voice ids look like `af_heart` /
// `am_fenrir` (two-letter language prefix + underscore); Orpheus ids like
// `tara`/`leo` do not.
const KOKORO_VOICE_RE = /^[a-z]{2}_/;

export function speechChunkLimit(voice?: string): number {
  if (voice && KOKORO_VOICE_RE.test(voice)) return KOKORO_SPEECH_CHUNK_CHARS;
  return ORPHEUS_SPEECH_CHUNK_CHARS;
}

// Strip markdown syntax, code fences, links, tables, emoji, and non-speech
// pictographs from raw assistant text without collapsing line breaks yet.
function stripMarkdownBody(raw: string): string {
  let s = raw;
  // <think>...</think> blocks (case-insensitive, multiline).
  s = s.replace(/<think>[\s\S]*?<\/think>/gi, " ");
  // Fenced code blocks become one short spoken placeholder.
  s = s.replace(/```[\s\S]*?(?:```|$)/g, " (code block omitted) ");
  // Images: ![alt](url) -> alt.
  s = s.replace(/!\[([^\]]*)\]\([^)]*\)/g, "$1");
  // Unwrap markdown links: [label](url) -> label.
  s = s.replace(/\[([^\]]*)\]\([^)]*\)/g, "$1");
  // Bare URLs read badly (letter-by-letter); drop them.
  s = s.replace(/https?:\/\/\S+/g, " ");
  // Markdown tables: drop separator rows (| --- | :---: |) entirely.
  s = s.replace(/^\s*\|?[\s|:-]*-[\s|:-]*\|[\s|:-]*$/gm, " ");
  // Table rows: drop the pipes so only the cell text remains.
  s = s.replace(/^\s*\|(.+)\|\s*$/gm, "$1 ");
  s = s.replace(/\|/g, " ");
  // Headings: strip leading #'s (but keep hash-numbers like #132 intact).
  s = s.replace(/^#{1,6}[ \t]*/gm, "");
  // Blockquote markers.
  s = s.replace(/^\s{0,3}>\s?/gm, "");
  // Bullet/numbered list markers at line starts.
  s = s.replace(/^\s*[-*+]\s+/gm, "");
  s = s.replace(/^\s*\d+[.)]\s+/gm, "");
  // Horizontal rules.
  s = s.replace(/^\s*[-*_]{3,}\s*$/gm, " ");
  // Inline code: keep the content, drop the backticks.
  s = s.replace(/`([^`\n]*)`/g, "$1");
  s = s.replace(/`/g, "");
  // Bold/italic/strikethrough markers.
  s = s.replace(/(\*{1,3}|_{1,3}|~~)(?=\S)([\s\S]*?\S)\1/g, "$2");
  // Hash-numbers (#132) speak as "number 132"; stray hashes go.
  s = s.replace(/#(\d{1,6})\b/g, "number $1 ");
  s = s.replace(/#/g, " ");
  // Emoji and other non-speech pictographs (symbols, dingbats, pictographs).
  s = s.replace(
    /[\u{1F000}-\u{1FAFF}\u{2600}-\u{27BF}\u{FE0F}\u{200D}\u{20E3}\u{2B00}-\u{2BFF}]/gu,
    " ",
  );
  // Em/en dashes read as short pauses.
  s = s.replace(/[ \t]*[—–][ \t]*/g, ", ");
  // Clean up doubled punctuation left by the strips above.
  s = s.replace(/,\s*,/g, ",");
  s = s.replace(/\.{4,}/g, "...");
  return s;
}

// Turn raw assistant markdown into something a TTS engine can speak: drop
// think blocks and code fences, unwrap links, strip inline markup, table
// syntax, emoji, and non-speech pictographs, collapse whitespace, and
// truncate cleanly at a sentence boundary.
export function stripMarkdownForSpeech(
  raw: string,
  maxChars: number = MAX_SPEECH_CHARS,
): string {
  const s = stripMarkdownBody(raw).replace(/\s+/g, " ").trim();
  if (s.length <= maxChars) return s;
  return truncateAtSentence(s, maxChars);
}

// Same markdown cleanup as stripMarkdownForSpeech, but preserves `\n`
// paragraph boundaries (collapsing horizontal whitespace per line and
// collapsing 2+ blank lines to `\n`) for splitTtsSentences(). Does not truncate
// at MAX_SPEECH_CHARS (1200): speak() bounds verbatim input at 8,000 chars and
// 24 chunks while splitTtsSentences packs each request to the engine limit.
export function cleanSpeechTextForTts(raw: string): string {
  return stripMarkdownBody(raw)
    .replace(/\r\n?/g, "\n")
    .split("\n")
    .map((line) => line.replace(/[ \t\f\v]+/g, " ").trim())
    .filter((line) => line !== "")
    .join("\n");
}

// Truncate at the last sentence boundary at or before maxChars; fall back to
// the last space, then a hard cut.
function truncateAtSentence(s: string, maxChars: number): string {
  const window = s.slice(0, maxChars);
  const boundary = Math.max(
    window.lastIndexOf(". "),
    window.lastIndexOf("! "),
    window.lastIndexOf("? "),
  );
  if (boundary >= 40) return window.slice(0, boundary + 1).trim();
  const space = window.lastIndexOf(" ");
  if (space >= 40) return window.slice(0, space).trim();
  return window.trim();
}

// Root-mean-square energy of a Float32 buffer for VAD detection.
export function computeRmsLevel(samples: Float32Array): number {
  if (samples.length === 0) return 0;
  let sum = 0;
  for (let i = 0; i < samples.length; i++) {
    sum += samples[i] * samples[i];
  }
  return Math.sqrt(sum / samples.length);
}

// --- auto-speak preference (localStorage) -----------------------------------

const AUTO_SPEAK_KEY = "wb.voice.autoSpeak";

// Default false: first-time users are not startled until they toggle it on
// or start a Voice Call.
export function loadAutoSpeakPreference(): boolean {
  if (typeof window === "undefined") return false;
  try {
    const raw = window.localStorage.getItem(AUTO_SPEAK_KEY);
    if (raw === null) return false;
    return raw === "true";
  } catch {
    return false;
  }
}

export function saveAutoSpeakPreference(next: boolean): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.setItem(AUTO_SPEAK_KEY, next ? "true" : "false");
  } catch {
    // private mode / blocked storage: preference simply does not persist.
  }
}

// --- plain-language spoken summary preference (localStorage) -----------------

const VOICE_SUMMARIZE_KEY = "wb.voice.summarize";

// Default true: auto-speak / hands-free replies speak a crisp 1–3 sentence
// plain-English summary aloud while keeping the full technical reply verbatim
// on screen.
export function loadVoiceSummarizePref(): boolean {
  if (typeof window === "undefined") return true;
  try {
    const raw = window.localStorage.getItem(VOICE_SUMMARIZE_KEY);
    if (raw === null) return true;
    return raw !== "false";
  } catch {
    return true;
  }
}

export function saveVoiceSummarizePref(next: boolean): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.setItem(VOICE_SUMMARIZE_KEY, next ? "true" : "false");
  } catch {
    // private mode / blocked storage: preference simply does not persist.
  }
}

// --- speech cadence speed (localStorage, Wave 36) -----------------------------

const VOICE_SPEED_KEY = "wb.voiceSpeed";

// Default 1.15: a snappier natural cadence on Kokoro `af_heart` without the
// pitch distortion extreme values cause.
export const DEFAULT_VOICE_SPEED = 1.15;
export const MIN_VOICE_SPEED = 0.75;
export const MAX_VOICE_SPEED = 1.5;

export function loadVoiceSpeed(): number {
  if (typeof window === "undefined") return DEFAULT_VOICE_SPEED;
  try {
    const raw = window.localStorage.getItem(VOICE_SPEED_KEY);
    if (raw === null) return DEFAULT_VOICE_SPEED;
    const parsed = Number(raw);
    if (!Number.isFinite(parsed)) return DEFAULT_VOICE_SPEED;
    return Math.min(MAX_VOICE_SPEED, Math.max(MIN_VOICE_SPEED, parsed));
  } catch {
    return DEFAULT_VOICE_SPEED;
  }
}

export function saveVoiceSpeed(next: number): void {
  const clamped = clampSpeechSpeed(next) ?? DEFAULT_VOICE_SPEED;
  if (typeof window === "undefined") return;
  try {
    window.localStorage.setItem(VOICE_SPEED_KEY, String(clamped));
  } catch {
    // private mode / blocked storage: preference simply does not persist.
  }
}

// --- preferred TTS voice (localStorage, per surface) ---------------------------

// Reads a saved voice id for the given storage key (e.g. "wb.voice.chatVoice").
// Returns "" when unset or storage is unavailable, meaning "use the server
// default voice".
export function loadPreferredVoice(storageKey: string): string {
  if (typeof window === "undefined") return "";
  try {
    return window.localStorage.getItem(storageKey) ?? "";
  } catch {
    return "";
  }
}

export function savePreferredVoice(storageKey: string, voice: string): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.setItem(storageKey, voice);
  } catch {
    // private mode / blocked storage: preference simply does not persist.
  }
}

// --- auto-speak seed tracking ---------------------------------------------------

export interface AutoSpeakMessageLike {
  id: string;
  role: string;
  text: string;
}

/**
 * Tracks which messages of a thread have already been seen so auto-speak only
 * fires for NEW assistant replies — never history. The old seed-key approach
 * (`${threadId}:${lastId}:${length}`) re-seeded on every new message, which
 * silently swallowed each fresh reply instead of speaking it.
 *
 * Pure and DOM-free: safe to unit-test in Node and to hold in a React ref.
 */
export class AutoSpeakTracker {
  private seededThreadId: string | null = null;
  private seenIds = new Set<string>();

  reset(): void {
    this.seededThreadId = null;
    this.seenIds.clear();
  }

  /**
   * Call when a thread's messages update.
   * - If threadId is null or loaded is false, does not seed yet (returns null).
   * - First loaded call for a threadId seeds all existing message ids (never
   *   speaks history).
   * - Subsequent calls for the same threadId mark any new message ids seen;
   *   if autoSpeak is true, returns the newest unseen non-empty assistant
   *   message text. If autoSpeak is false, still marks unseen ids seen so
   *   enabling autoSpeak later never replays older replies.
   */
  observe(
    threadId: string | null,
    loaded: boolean,
    messages: readonly AutoSpeakMessageLike[],
    autoSpeak: boolean,
  ): string | null {
    if (threadId === null || !loaded) return null;
    if (this.seededThreadId !== threadId) {
      // First loaded pass for this thread: record history, speak nothing.
      this.seededThreadId = threadId;
      for (const m of messages) this.seenIds.add(m.id);
      return null;
    }
    let newest: string | null = null;
    for (const m of messages) {
      if (this.seenIds.has(m.id)) continue;
      if (m.role !== "assistant") {
        // User/system messages are never spoken, but count as seen.
        this.seenIds.add(m.id);
        continue;
      }
      if (m.text.trim() === "") {
        // Streaming placeholder: not speakable yet, and must NOT be marked
        // spoken before its text arrives.
        continue;
      }
      this.seenIds.add(m.id);
      newest = m.text;
    }
    return autoSpeak ? newest : null;
  }
}

// --- sentence chunking ---------------------------------------------------------

// Split cleaned speech text into TTS-safe chunks. Sentences are split on
// [.!?]+ boundaries; very short adjacent sentences are combined while they fit
// within maxChunkChars; oversized sentences are hard-split on commas, then
// semicolons, then word boundaries. NO chunk ever exceeds maxChunkChars, and
// empty/punctuation-only chunks are dropped.
export function splitSpeechChunks(
  text: string,
  maxChunkChars: number = SPEECH_CHUNK_CHARS,
): string[] {
  const limit = Math.max(1, Math.floor(maxChunkChars));
  const sentences: string[] = [];
  // Split on sentence terminators, keeping the terminators attached so chunks
  // read naturally.
  const pieces = text.match(/[^.!?]+[.!?]*|\S+/g);
  for (const piece of pieces ?? []) {
    const p = piece.trim();
    if (p === "") continue;
    sentences.push(p);
  }
  const chunks: string[] = [];
  let current = "";
  const flushCurrent = (): void => {
    if (current !== "") chunks.push(current);
    current = "";
  };
  for (const sentence of sentences) {
    if (sentence.length > limit) {
      // Oversized: flush what we have, then hard-split the long sentence.
      flushCurrent();
      for (const part of hardSplitSentence(sentence, limit)) {
        chunks.push(part);
      }
      continue;
    }
    if (current === "") {
      current = sentence;
      continue;
    }
    if (current.length + 1 + sentence.length <= limit) {
      current = `${current} ${sentence}`;
    } else {
      flushCurrent();
      current = sentence;
    }
  }
  flushCurrent();
  return chunks.filter((c) => c.trim() !== "" && /[A-Za-z0-9]/.test(c));
}

// Hard-split one oversized sentence without ever exceeding limit chars:
// prefer commas, then semicolons, then word boundaries; worst case a raw cut.
function hardSplitSentence(sentence: string, limit: number): string[] {
  const parts: string[] = [];
  let rest = sentence.trim();
  while (rest.length > limit) {
    let cut = -1;
    const comma = rest.slice(0, limit).lastIndexOf(",");
    if (comma > 0) cut = comma + 1;
    if (cut <= 0) {
      const semi = rest.slice(0, limit).lastIndexOf(";");
      if (semi > 0) cut = semi + 1;
    }
    if (cut <= 0) {
      const space = rest.lastIndexOf(" ", limit - 1);
      if (space > 0) cut = space;
    }
    if (cut <= 0) cut = limit; // single very long token: raw cut.
    const head = rest.slice(0, cut).trim();
    if (head !== "") parts.push(head);
    rest = rest.slice(cut).trimStart();
  }
  if (rest !== "") parts.push(rest);
  return parts.filter((p) => p !== "" && /[A-Za-z0-9]/.test(p));
}

// --- TTS playback -------------------------------------------------------------

export interface PlaybackStateListener {
  (speaking: boolean): void;
}

export interface SpeakOptions {
  /**
   * When true, summarize long/technical replies via POST /api/v1/voice/summarize
   * into 1–3 plain-English sentences and then pipeline them sentence-by-sentence
   * through POST /api/v1/voice/tts (`summarize: false`), falling back to a
   * single POST /api/v1/voice/tts (`summarize: true`) if `/summarize` is
   * unavailable. Default false (verbatim playback uses local markdown
   * stripping and sentence chunking).
   */
  summarize?: boolean;
  /**
   * Native speech speed (Kokoro/OpenAI `speed`), clamped to 0.75..1.50.
   * Callers default this to the saved `wb.voiceSpeed` preference (1.15x).
   */
  speed?: number;
}

const MAX_SUMMARIZE_REQUEST_CHARS = 24000;

function shouldSummarizeText(withoutThink: string): boolean {
  if (withoutThink.length > SUMMARIZE_MIN_PLAIN_CHARS) return true;
  if (/```|https?:\/\/|^\s*#{1,6}\s|^\s*\|.*\|/m.test(withoutThink)) {
    return true;
  }
  return /(?:^|[\s(\["'`])(?:\/[A-Za-z0-9_.-]+(?:\/[A-Za-z0-9_.-]+)+|[A-Za-z0-9_.-]+(?:\/[A-Za-z0-9_.-]+){2,}|[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+\.[A-Za-z0-9]{1,5}\b)/.test(
    withoutThink,
  );
}

interface ChunkAudio {
  audio: HTMLAudioElement;
  url: string;
  settled: boolean;
  cleanup: () => void;
  resolve: () => void;
  reject: (err: Error) => void;
}

// 44-byte silent WAV: the smallest decodeable audio payload browsers accept
// for gesture unlocking. Playing (then immediately pausing) THIS synchronously
// inside a user tap primes the audio element so later async play() calls —
// when assistant TTS arrives outside any gesture — are not blocked by iOS
// Safari / Android Chrome autoplay policy (NotAllowedError).
export const SILENT_WAV_DATA_URI =
  "data:audio/wav;base64,UklGRiQAAABXQVZFZm10IBAAAAABAAEARKwAAIhYAQACABAAZGF0YQAAAAA=";

// Live VoicePlaybackController instances, used by unlockVoicePlayback() so a
// single user-gesture tap (Call / Dictate / Auto-Speak / Test Speaker) primes
// the TTS audio element of EVERY mounted playback controller — including the
// chat player and the Tomte inspector player owned elsewhere in the tree.
const livePlayers = new Set<VoicePlaybackController>();

/**
 * Mobile audio fix entry point: call SYNCHRONOUSLY inside any user-gesture
 * handler that starts a voice interaction. Primes every live controller's
 * persistent audio element with the 44-byte silent WAV so later async TTS
 * playback is not blocked by iOS Safari / Android Chrome autoplay policy.
 */
export function unlockVoicePlayback(): void {
  for (const player of livePlayers) {
    player.unlock();
  }
}

// Test hook (mirrors __resetSharedVoiceProbe): clears the gesture-unlock
// registry so unit tests never prime controllers leaked by earlier tests.
export function __resetLiveVoicePlayers(): void {
  for (const player of livePlayers) {
    player.__resetUnlockState();
  }
  livePlayers.clear();
}

export class VoicePlaybackController {
  private audio: HTMLAudioElement | null = null;
  private objectUrl: string | null = null;
  private inflight: AbortController | null = null;
  private seq = 0;
  // `speaking` truth flag: drives the EQ indicator. ALWAYS returns to false
  // on normal finish, error, OR stop — tracked via setActive so a listener is
  // only notified on an actual transition.
  private active = false;
  // All chunks of the current speak() call: revoked on stop()/barge-in even
  // if they were only prefetched, never played.
  private chunkAudios = new Set<ChunkAudio>();

  // Mobile audio fix (Kit live test, iOS Safari / Android Chrome): ONE
  // persistent reusable audio element, created lazily and primed inside a
  // user gesture via unlock(). A brand-new `new Audio(url)` element created
  // asynchronously (when a reply arrives) has never seen a tap, so mobile
  // browsers silently block its play() with NotAllowedError. Reusing the
  // unlocked element keeps async TTS playback audible. Falls back to a
  // per-chunk element only when the persistent one cannot be created (no
  // DOM — e.g. jsdom-style test doubles).
  private persistent: HTMLAudioElement | null = null;
  // True once the gesture unlock has primed the persistent element, so
  // unlock() is a cheap no-op afterwards.
  private primed = false;

  constructor(private onStateChange?: PlaybackStateListener) {
    // Register with the gesture-unlock registry so unlockVoicePlayback()
    // primes this controller from any user tap elsewhere in the tree.
    livePlayers.add(this);
  }

  /** Stop playback and unregister from the gesture-unlock registry (teardown). */
  dispose(): void {
    this.stop();
    livePlayers.delete(this);
    this.persistent = null;
  }

  /** Test hook: drop the primed/unlocked element state without unregistering. */
  __resetUnlockState(): void {
    this.persistent = null;
    this.primed = false;
  }

  private getAudioElement(): HTMLAudioElement | null {
    if (this.persistent === null && typeof Audio !== "undefined") {
      const el = new Audio();
      // Prevent iOS Safari fullscreen media takeover and start buffering early.
      (el as HTMLAudioElement & { playsInline?: boolean }).playsInline = true;
      el.preload = "auto";
      this.persistent = el;
    }
    return this.persistent;
  }

  /**
   * Prime the persistent audio element INSIDE a user gesture (tap/click
   * handler): synchronously plays a 44-byte silent WAV and pauses it right
   * away. After this, later async play() calls on the reused element are
   * exempt from mobile autoplay policy. Safe to call anytime — a no-op
   * without a DOM or after the first successful prime.
   */
  unlock(): void {
    if (this.primed) return;
    const el = this.getAudioElement();
    if (el === null) return;
    try {
      el.src = SILENT_WAV_DATA_URI;
      const p = el.play();
      if (p !== undefined) {
        p.then(() => {
          // Keep the silent clip paused: the element stays unlocked but
          // silent so the next TTS chunk is the only audible output.
          el.pause();
          this.primed = true;
        }).catch(() => {
          // Autoplay still blocked (or no user activation): retry on the
          // next gesture instead of latching primed.
        });
      } else {
        // Legacy play() without a promise: paused synchronously right away.
        el.pause();
        this.primed = true;
      }
    } catch {
      // No decodeable audio in this environment: stay unprimed, no crash.
    }
  }

  private setActive(next: boolean): void {
    if (this.active === next) return;
    this.active = next;
    this.onStateChange?.(next);
  }

  // Speak text: barge-in on anything in flight, then either:
  // - summarize:true  → for long/technical replies, call POST /api/v1/voice/summarize
  //   first, then pipeline its spoken summary sentence-by-sentence through
  //   splitTtsSentences + POST /api/v1/voice/tts (falls back to a single
  //   summarize:true TTS request if /summarize fails on an older server);
  // - summarize:false (or short plain text) → strip markdown locally and play
  //   sentence chunks sequentially with strict prefetch-1 on play() start
  //   (engine-aware chunk budget: Kokoro 380 chars, Orpheus 180, up to 24 chunks).
  // Resolves when playback ends (or immediately on stop/supersession).
  async speak(
    text: string,
    voice?: string,
    opts?: SpeakOptions,
  ): Promise<void> {
    this.stop();
    const summarize = opts?.summarize === true;
    const withoutThink = text
      .replace(/<think>[\s\S]*?<\/think>/gi, " ")
      .trim();
    if (withoutThink === "") return;

    const chunkText = (rawSpeech: string): string[] => {
      const cleaned = cleanSpeechTextForTts(rawSpeech).slice(
        0,
        MAX_VERBATIM_SPEECH_CHARS,
      );
      return splitTtsSentences(cleaned, {
        firstMaxChars: FIRST_CHUNK_MAX_CHARS,
        maxChars: speechChunkLimit(voice),
      }).slice(0, MAX_SPEECH_CHUNKS);
    };

    const needsSummarizeCall = summarize && shouldSummarizeText(withoutThink);
    let initialChunks: string[] | null = null;
    if (!needsSummarizeCall) {
      initialChunks = chunkText(text);
      if (initialChunks.length === 0) return;
    }

    if (typeof window === "undefined" || typeof Audio === "undefined") {
      return;
    }
    const mySeq = ++this.seq;
    const abort = new AbortController();
    this.inflight = abort;
    this.setActive(true);
    const speed = clampSpeechSpeed(opts?.speed);

    let completedCleanly = false;
    let firstError: Error | null = null;
    try {
      let chunks: string[];
      let ttsSummarizeFallback = false;
      if (needsSummarizeCall) {
        try {
          const summaryRes = await summarizeSpeech(
            withoutThink.slice(0, MAX_SUMMARIZE_REQUEST_CHARS),
            abort.signal,
          );
          if (mySeq !== this.seq || abort.signal.aborted) return;
          const summaryChunks = chunkText(summaryRes.text);
          if (summaryChunks.length === 0) return;
          chunks = summaryChunks;
        } catch (err) {
          if (
            mySeq !== this.seq ||
            abort.signal.aborted ||
            (err as Error)?.name === "AbortError"
          ) {
            return;
          }
          // Older server (404) or transient summarize error: fall back to the
          // single-request POST /api/v1/voice/tts (summarize: true) path.
          chunks = [withoutThink.slice(0, MAX_SUMMARIZE_REQUEST_CHARS)];
          ttsSummarizeFallback = true;
        }
      } else {
        chunks = initialChunks!;
      }

      const chunkOpts = {
        ...(ttsSummarizeFallback ? { summarize: true } : {}),
        ...(speed !== undefined ? { speed } : {}),
      };

      // Strict prefetch-1 concurrency: fetch chunk 0 immediately; trigger
      // prefetch of chunk i+1 ONLY inside playChunk's onPlaybackStarted callback
      // after audio.play() resolves (at most 1 prefetched request in flight
      // while chunk i plays). All requests share `abort.signal`, so stop(),
      // supersession, or any failure immediately aborts pending synthesis.
      const synthAhead = (idx: number): Promise<Blob> => {
        const p = synthesizeSpeech(chunks[idx], voice, abort.signal, chunkOpts);
        // Swallow rejected promise when aborted during prefetch so Node/Vitest
        // never sees an unhandledRejection; the await site still handles it.
        p.catch(() => undefined);
        return p;
      };
      const inFlight = new Map<number, Promise<Blob>>();
      const prefetch = (idx: number): Promise<Blob> => {
        let p = inFlight.get(idx);
        if (!p) {
          p = synthAhead(idx);
          inFlight.set(idx, p);
        }
        return p;
      };
      prefetch(0);
      for (let i = 0; i < chunks.length; i++) {
        const blob = await prefetch(i);
        inFlight.delete(i);
        if (mySeq !== this.seq || abort.signal.aborted) return;
        await this.playChunk(blob, mySeq, () => {
          if (mySeq !== this.seq || abort.signal.aborted) return;
          if (i + 1 < chunks.length) void prefetch(i + 1);
        });
        if (mySeq !== this.seq || abort.signal.aborted) return;
      }
      completedCleanly = true;
    } catch (err) {
      if (
        mySeq !== this.seq ||
        abort.signal.aborted ||
        (err as Error)?.name === "AbortError"
      ) {
        return;
      }
      firstError = err instanceof Error ? err : new Error(String(err));
    } finally {
      if (!completedCleanly && !abort.signal.aborted) {
        abort.abort();
      }
      if (this.inflight === abort) this.inflight = null;
      if (mySeq === this.seq) {
        this.setActive(false);
      }
    }
    if (firstError) throw firstError;
  }

  // Play one chunk to completion; invokes `onPlaybackStarted` only after
  // `audio.play()` resolves while still active on this generation. Resolves on
  // natural end (or cancellation), rejects on a playback error.
  private playChunk(
    blob: Blob,
    mySeq: number,
    onPlaybackStarted?: () => void,
  ): Promise<void> {
    return new Promise<void>((resolve, reject) => {
      const url = URL.createObjectURL(blob);
      // Mobile audio fix: reuse the ONE persistent, gesture-unlocked element
      // instead of creating a fresh `new Audio(url)` that mobile browsers
      // would silently block. Fallback chain: persistent element (constructed
      // with no URL, unlocked in-gesture), else a per-chunk element created
      // WITH the blob URL (jsdom-style test doubles whose Audio constructor
      // takes the URL).
      const audio = this.getAudioElement() ?? new Audio(url);
      let cleaned = false;
      const cleanup = (): void => {
        if (cleaned) return;
        cleaned = true;
        audio.removeEventListener?.("ended", finish);
        audio.removeEventListener?.("error", onError);
        this.detachChunkEntry(entry);
        this.revokeUrl(url);
      };
      const entry: ChunkAudio = {
        audio,
        url,
        settled: false,
        cleanup,
        resolve: () => resolve(),
        reject: (err) => reject(err),
      };
      this.chunkAudios.add(entry);
      // Keep the legacy single-audio fields pointing at the latest chunk so
      // stop() can pause instantly.
      this.audio = audio;
      this.objectUrl = url;
      const finish = (): void => {
        if (entry.settled) return;
        entry.settled = true;
        cleanup();
        resolve();
      };
      const fail = (err: Error): void => {
        if (entry.settled) return;
        entry.settled = true;
        cleanup();
        reject(err);
      };
      const onError = (): void => {
        if (entry.settled) return;
        fail(new Error("audio playback error"));
      };
      audio.addEventListener("ended", finish);
      audio.addEventListener("error", onError);
      // Point the element at this chunk's blob and (re)start playback.
      audio.src = url;
      audio.load?.();
      let playResult: Promise<unknown> | undefined;
      try {
        playResult = audio.play();
      } catch (err) {
        fail(err instanceof Error ? err : new Error("audio play failed"));
        return;
      }
      Promise.resolve(playResult).then(
        () => {
          if (entry.settled || mySeq !== this.seq) return;
          onPlaybackStarted?.();
        },
        (err: unknown) => {
          if (entry.settled) return;
          fail(err instanceof Error ? err : new Error("audio play failed"));
        },
      );
      if (mySeq !== this.seq) finish();
    });
  }

  // Barge-in: abort every pending TTS fetch, remove audio listeners, pause
  // playback, and revoke every object URL exactly once.
  stop(): void {
    this.seq++;
    if (this.inflight) {
      this.inflight.abort();
      this.inflight = null;
    }
    for (const entry of [...this.chunkAudios]) {
      entry.audio.pause();
      entry.cleanup();
      if (!entry.settled) {
        entry.settled = true;
        entry.resolve();
      }
    }
    this.chunkAudios.clear();
    const legacyUrl = this.objectUrl;
    if (this.audio) {
      const wasPlaying = this.audio;
      this.audio = null;
      this.objectUrl = null;
      wasPlaying.pause();
    }
    if (legacyUrl) this.revokeUrl(legacyUrl);
    // Always clear `speaking` — even when audio is still null because TTS
    // synthesis has not produced the first chunk yet.
    this.setActive(false);
  }

  // Remove a chunk entry from the live registry and clear matching active
  // audio references so stale generations or stop() cannot touch it again.
  private detachChunkEntry(entry: ChunkAudio): void {
    this.chunkAudios.delete(entry);
    if (this.audio === entry.audio) {
      this.audio = null;
      this.objectUrl = null;
    }
  }

  private revokeUrl(url: string | null): void {
    if (url && typeof URL !== "undefined" && URL.revokeObjectURL) {
      try {
        URL.revokeObjectURL(url);
      } catch {
        // already revoked
      }
    }
  }
}

// --- microphone capture -------------------------------------------------------

// Always request browser AEC/NS/AGC so speakerphone TTS audio is attenuated
// at the hardware/WebRTC layer in addition to half-duplex VAD gating.
export const VOICE_AUDIO_CONSTRAINTS: MediaTrackConstraints = {
  echoCancellation: true,
  noiseSuppression: true,
  autoGainControl: true,
};

// Wave 36 snappier VAD: the end-of-speech silence tail tightened from 1350ms
// to 850ms, shaving ~500ms off every voice turn while the 40ms RMS poll and
// the minimum-speech floor keep natural mid-sentence pauses from clipping.
export const DEFAULT_HANDS_FREE_SILENCE_MS = 850;
export const DEFAULT_HANDS_FREE_SPEECH_THRESHOLD = 0.022;
export const DEFAULT_HANDS_FREE_MIN_SPEECH_MS = 180;
export const DEFAULT_POST_PLAYBACK_COOLDOWN_MS = 400;
// Wave 36 hands-free robustness (Kit live catch, Tomte tab): a fixed static
// RMS threshold can stay permanently triggered when ambient noise / mic gain
// sits at or above it — `lastSpeechAt` resets every 40ms poll and the
// silence tail NEVER fires, so dictated speech hangs forever unsent. Two
// safety nets: an adaptive noise floor (the effective speech threshold rises
// with measured ambient energy) and a hard max-utterance cutoff that ALWAYS
// finalizes a stuck segment instead of hanging it.
export const DEFAULT_MAX_UTTERANCE_MS = 25_000;
export const ADAPTIVE_SPEECH_MULTIPLIER = 2.2;
// Noise-floor adaptation rates: fast to rise (fan switched on), slow to fall.
const NOISE_RISE_ALPHA = 0.2;
const NOISE_FALL_ALPHA = 0.02;

const VAD_POLL_MS = 40;
const MIN_VOICED_MS = 120;

export interface HandsFreeCallOptions {
  onSpeechStart?: () => void;
  onUtteranceBlob: (blob: Blob) => void;
  onError?: (err: Error) => void;
  /**
   * Optional predicate returning true while TTS is loading or speaking.
   * While true (and for `postPlaybackCooldownMs` afterwards), hands-free VAD
   * suspends listening (half-duplex) so speaker echo cannot trigger false
   * barge-ins or empty STT uploads.
   */
  isPlaybackActive?: () => boolean;
  /**
   * Cooldown (ms) after TTS playback ends before VAD resumes listening,
   * preventing speaker tail / room reverb from re-triggering. Default 400ms;
   * Wave 36 live-echo catch: callers keep >= 500ms after the FINAL chunk.
   */
  postPlaybackCooldownMs?: number;
  silenceMs?: number;
  speechThreshold?: number;
  // Minimum speech duration before an utterance blob is delivered; shorter
  // "speech" is a noise click, not an utterance. Default 350ms.
  minSpeechMs?: number;
  // Minimum peak RMS energy across the segment before uploading to STT;
  // defaults to speechThreshold.
  minPeakRms?: number;
  /**
   * Hard safety cutoff (ms): a stuck segment ALWAYS finalizes (and sends)
   * after this long, even if the adaptive floor never sees silence — a
   * dictated message must never hang unsent because ambient noise kept the
   * segment "voiced". Default 25s.
   */
  maxUtteranceMs?: number;
  /**
   * Adaptive noise floor: true (default) tracks the ambient RMS floor while
   * unvoiced and raises the effective speech threshold to
   * max(speechThreshold, noiseFloor * ADAPTIVE_SPEECH_MULTIPLIER), so a room
   * whose noise sits above the static default still finalizes utterances.
   */
  adaptiveNoiseFloor?: boolean;
}

// Fragments smaller than this never contain decodeable audio: forwarding them
// to /api/v1/voice/stt crashes the voice server's PyAV with a 500.
export const MIN_STT_AUDIO_BYTES = 512;

// Smallest blob worth transcribing from hands-free VAD: drops tiny noise
// clicks / header-only fragments before they reach STT.
const MIN_UTTERANCE_BYTES = 1024;

interface ActiveSegment {
  recorder: MediaRecorder;
  chunks: Blob[];
  startedAt: number;
  lastSpeechAt: number;
  voicedMs: number;
  peakRms: number;
  discarded: boolean;
}

/** Pure gate for the Call-mode mic-mute shortcut (exported for unit tests).
 *
 *  Bare `M` (no ctrl/meta/alt, not a repeat) toggles mute when the event is
 *  NOT originating from an editable element; `Alt+M` (alt, no ctrl/meta, not
 *  a repeat) toggles from anywhere, including inside the composer textarea.
 *  Anything else (or a repeat) is ignored. Pure: no DOM, no listeners.
 */
export function muteHotkeyFor(
  ev: Pick<KeyboardEvent, "key" | "altKey" | "ctrlKey" | "metaKey" | "repeat"> & {
    code?: string;
    isComposing?: boolean;
    keyCode?: number;
    /** Whether the event target is an editable element (input/textarea/
     *  select/contenteditable); callers derive this from the DOM. */
    inEditable: boolean;
  },
): "toggle" | null {
  if (ev.isComposing === true || ev.keyCode === 229) return null;
  if (ev.repeat) return null;
  const isM =
    (ev.key ?? "").toLowerCase() === "m" || (ev.altKey && ev.code === "KeyM");
  if (!isM) return null;
  if (ev.altKey && !ev.ctrlKey && !ev.metaKey) return "toggle";
  if (!ev.ctrlKey && !ev.metaKey && !ev.altKey && !ev.inEditable) {
    return "toggle";
  }
  return null;
}

const RECORDING_MIME_CANDIDATES = [
  "audio/webm;codecs=opus",
  "audio/webm",
  "audio/mp4;codecs=mp4a.40.2",
  "audio/mp4",
  "audio/ogg;codecs=opus",
  "audio/ogg",
] as const;

export function pickMimeType(
  isSupported:
    ((mime: string) => boolean) | undefined = typeof MediaRecorder !==
    "undefined" && typeof MediaRecorder.isTypeSupported === "function"
    ? (m) => MediaRecorder.isTypeSupported(m)
    : undefined,
): string | undefined {
  if (!isSupported) return undefined;
  for (const c of RECORDING_MIME_CANDIDATES) {
    try {
      if (isSupported(c)) return c;
    } catch {
      // ignore browser quirk
    }
  }
  return undefined;
}

export function audioExtensionForMime(mimeType: string): string {
  const base = mimeType.split(";")[0].trim().toLowerCase();
  switch (base) {
    case "audio/mp4":
    case "audio/x-mp4":
    case "video/mp4":
      return "mp4";
    case "audio/m4a":
    case "audio/x-m4a":
      return "m4a";
    case "audio/aac":
      return "aac";
    case "audio/ogg":
      return "ogg";
    case "audio/wav":
    case "audio/x-wav":
      return "wav";
    case "audio/mpeg":
    case "audio/mp3":
      return "mp3";
    case "audio/flac":
      return "flac";
    case "audio/webm":
    default:
      return "webm";
  }
}

export function audioFilenameForBlob(
  blob: Pick<Blob, "type">,
  baseName = "utterance",
): string {
  const ext = audioExtensionForMime(blob.type || "");
  return `${baseName}.${ext}`;
}

export class VoiceRecorderController {
  private stream: MediaStream | null = null;
  private recorder: MediaRecorder | null = null;
  private recorderMime: string | undefined = undefined;
  private chunks: Blob[] = [];
  private stopped = false;
  private hfTimer: ReturnType<typeof setTimeout> | null = null;
  private segment: MediaRecorder | null = null;
  private activeSegment: ActiveSegment | null = null;
  private callSeq = 0;
  private captureGen = 0;
  private callActive = false;
  private audioCtx: AudioContext | null = null;
  private playbackActive = false;
  private lastPlaybackEndedAt: number | null = null;
  // Call-mode mic mute (Call Mode Mute Button): when true, the live MediaStream
  // tracks are hardware-disabled (track.enabled = false — the stream stays
  // ALIVE so unmuting is instant, with zero new getUserMedia prompts), any
  // in-progress segment is discarded without an STT upload, and the hands-free
  // VAD tick suspends speech detection / barge-in / auto-send entirely. TTS
  // playback is untouched — muting silences the user's mic, not the agent's
  // voice.
  private micMuted = false;

  /**
   * Inform the controller whether TTS playback is currently active (loading or
   * speaking). When active, hands-free VAD is suspended (half-duplex) and waits
   * for the post-playback cooldown before resuming mic capture.
   */
  setPlaybackActive(active: boolean): void {
    if (this.playbackActive === active) return;
    this.playbackActive = active;
    if (!active) {
      this.lastPlaybackEndedAt = Date.now();
    }
  }

  /**
   * Call-mode mic mute toggle. `enabled=false` hardware-disables every audio
   * track of the live stream WITHOUT stopping it (the track stays live, so
   * unmuting needs no new getUserMedia prompt and no mic re-permission);
   * any in-progress utterance segment is discarded cleanly — zero
   * /api/v1/voice/stt uploads, no turn sent. Unmuting re-enables the tracks
   * and resets the VAD silence/cooldown state so the pre-mute segment can
   * never trigger a stale send.
   */
  setMicMuted(muted: boolean): void {
    this.micMuted = muted;
    const stream = this.stream;
    if (stream) {
      this.applyMicMuteToStream(stream, muted);
    }
    if (muted) {
      this.captureGen++;
      // Discard any capture in progress right now: no STT upload, no send.
      this.discardSegment(this.activeSegment);
    } else {
      // Fresh VAD timers: pre-mute silence / cooldown never leaks into a
      // stale auto-send after unmuting.
      this.lastPlaybackEndedAt = null;
    }
  }

  // Push-to-talk: start recording; stopRecording() resolves with the blob.
  async startRecording(): Promise<void> {
    this.teardownMic();
    this.stopped = false;
    const stream = await navigator.mediaDevices.getUserMedia({
      audio: VOICE_AUDIO_CONSTRAINTS,
    });
    this.stream = stream;
    const mime = pickMimeType();
    this.recorderMime = mime;
    const recorder = new MediaRecorder(
      stream,
      mime ? { mimeType: mime } : undefined,
    );
    this.recorder = recorder;
    this.chunks = [];
    recorder.ondataavailable = (ev) => {
      if (ev.data && ev.data.size > 0) this.chunks.push(ev.data);
    };
    // 100ms timeslice: utterance segments flush to STT fast.
    recorder.start(100);
  }

  async stopRecording(): Promise<Blob | null> {
    const recorder = this.recorder;
    if (!recorder) return null;
    this.stopped = true;
    return new Promise<Blob | null>((resolve) => {
      recorder.onstop = () => {
        const mimeType =
          recorder.mimeType ||
          this.chunks[0]?.type ||
          this.recorderMime ||
          "audio/webm";
        const blob =
          this.chunks.length > 0
            ? new Blob(this.chunks, { type: mimeType })
            : null;
        this.chunks = [];
        this.recorderMime = undefined;
        this.teardownMic();
        resolve(blob);
      };
      try {
        recorder.stop();
      } catch {
        this.teardownMic();
        resolve(null);
      }
    });
  }

  // Hands-free VAD loop: poll RMS energy every 40ms; silence for silenceMs
  // (default 850ms) finalizes the segment via onUtteranceBlob, and the loop
  // keeps listening until stopHandsFreeCall(). Suspends VAD while TTS playback
  // is active plus a post-playback cooldown so speaker echo never self-triggers.
  async startHandsFreeCall(opts: HandsFreeCallOptions): Promise<void> {
    const {
      onSpeechStart,
      onUtteranceBlob,
      onError,
      isPlaybackActive,
      postPlaybackCooldownMs = DEFAULT_POST_PLAYBACK_COOLDOWN_MS,
      silenceMs = DEFAULT_HANDS_FREE_SILENCE_MS,
      speechThreshold = DEFAULT_HANDS_FREE_SPEECH_THRESHOLD,
      minSpeechMs = DEFAULT_HANDS_FREE_MIN_SPEECH_MS,
      minPeakRms = speechThreshold,
      maxUtteranceMs = DEFAULT_MAX_UTTERANCE_MS,
      adaptiveNoiseFloor = true,
    } = opts;
    this.teardownMic();
    this.stopped = false;
    this.callActive = true;
    // Initialize unmuted BEFORE yielding to getUserMedia() so a mute toggle
    // clicked during mic acquisition is preserved rather than overwritten.
    this.micMuted = false;
    const myCallSeq = ++this.callSeq;
    if (!this.playbackActive) {
      this.lastPlaybackEndedAt = null;
    }
    let stream: MediaStream;
    try {
      stream = await navigator.mediaDevices.getUserMedia({
        audio: VOICE_AUDIO_CONSTRAINTS,
      });
    } catch (err) {
      if (myCallSeq !== this.callSeq) return;
      this.micMuted = false;
      this.callActive = false;
      this.stopped = true;
      this.captureGen++;
      this.callSeq++;
      this.lastPlaybackEndedAt = null;
      onError?.(err as Error);
      return;
    }
    if (this.stopped || myCallSeq !== this.callSeq) {
      this.stopAllTracks(stream);
      return;
    }
    this.stream = stream;
    // Apply current mute state (may have flipped while getUserMedia was pending)
    // to every acquired audio track BEFORE starting VAD.
    this.applyMicMuteToStream(stream, this.micMuted);
    const AudioCtx =
      (typeof window !== "undefined" &&
        (window.AudioContext ||
          (window as unknown as { webkitAudioContext?: typeof AudioContext })
            .webkitAudioContext)) ||
      AudioContext;
    const ctx = new AudioCtx();
    this.audioCtx = ctx;
    void ctx.resume?.()?.catch?.(() => undefined);
    const source = ctx.createMediaStreamSource(stream);
    const analyser = ctx.createAnalyser();
    analyser.fftSize = 2048;
    source.connect(analyser);
    const buf = new Float32Array(analyser.fftSize);

    const isPlaybackBusy = (): boolean =>
      this.playbackActive || Boolean(isPlaybackActive?.());
    let wasPlaybackActive = isPlaybackBusy();
    let cooldownUntil = 0;
    // Adaptive noise floor (Kit live catch): tracks ambient RMS while no
    // segment is open, so a room whose noise sits above the static threshold
    // still produces a finalizable silence gap. Fast to rise, slow to fall;
    // never adapts while a segment is open (speech must not poison the floor)
    // nor during playback/cooldown (speaker echo must not either).
    let noiseFloor = speechThreshold;
    const effectiveThreshold = (): number =>
      adaptiveNoiseFloor
        ? Math.max(speechThreshold, noiseFloor * ADAPTIVE_SPEECH_MULTIPLIER)
        : speechThreshold;

    const startSegment = (now: number, initialLevel: number): void => {
      const segGen = this.captureGen;
      const mime = pickMimeType();
      const recorder = new MediaRecorder(
        stream,
        mime ? { mimeType: mime } : undefined,
      );
      const seg: ActiveSegment = {
        recorder,
        chunks: [],
        startedAt: now,
        lastSpeechAt: now,
        voicedMs: VAD_POLL_MS,
        peakRms: initialLevel,
        discarded: false,
      };
      this.segment = recorder;
      this.activeSegment = seg;
      recorder.ondataavailable = (ev) => {
        if (
          seg.discarded ||
          segGen !== this.captureGen ||
          this.micMuted ||
          !this.callActive
        ) {
          return;
        }
        if (ev.data && ev.data.size > 0) seg.chunks.push(ev.data);
      };
      recorder.onstop = () => {
        if (this.segment === seg.recorder) this.segment = null;
        if (this.activeSegment === seg) this.activeSegment = null;
        if (
          this.stopped ||
          myCallSeq !== this.callSeq ||
          seg.discarded ||
          segGen !== this.captureGen ||
          this.micMuted ||
          !this.callActive
        ) {
          seg.chunks = [];
          return;
        }
        const mimeType =
          seg.recorder.mimeType || seg.chunks[0]?.type || mime || "audio/webm";
        const blob =
          seg.chunks.length > 0
            ? new Blob(seg.chunks, {
                type: mimeType,
              })
            : null;
        seg.chunks = [];
        // Measure speech span excluding the trailing silenceMs window, plus
        // accumulated voiced duration and peak RMS so brief clicks or silent
        // clips never trigger wasted / failing STT uploads.
        const speechSpanMs = seg.lastSpeechAt - seg.startedAt + VAD_POLL_MS;
        const minVoicedMs = Math.min(minSpeechMs, MIN_VOICED_MS);
        if (
          blob &&
          blob.size >= MIN_UTTERANCE_BYTES &&
          speechSpanMs >= minSpeechMs &&
          seg.voicedMs >= minVoicedMs &&
          seg.peakRms >= minPeakRms
        ) {
          onUtteranceBlob(blob);
        }
      };
      recorder.start(100);
    };

    const stopActiveSegment = (discard: boolean): void => {
      const seg = this.activeSegment;
      if (!seg) return;
      if (discard) {
        this.discardSegment(seg);
        return;
      }
      this.activeSegment = null;
      if (seg.recorder.state !== "inactive") {
        try {
          seg.recorder.stop();
        } catch {
          if (this.segment === seg.recorder) this.segment = null;
        }
      }
    };

    const tick = (): void => {
      if (this.stopped || myCallSeq !== this.callSeq) return;
      const now = Date.now();
      if (this.micMuted) {
        // Muted: no VAD speech detection, no barge-in, no auto-send. The
        // stream stays alive (tracks hardware-disabled) so unmuting is
        // instant. Keep the poll alive so the loop resumes on unmute.
        this.hfTimer = setTimeout(tick, VAD_POLL_MS);
        return;
      }
      if (isPlaybackBusy()) {
        wasPlaybackActive = true;
        if (this.activeSegment) {
          stopActiveSegment(true);
        }
        this.hfTimer = setTimeout(tick, VAD_POLL_MS);
        return;
      }
      if (wasPlaybackActive) {
        wasPlaybackActive = false;
        cooldownUntil = Math.max(cooldownUntil, now + postPlaybackCooldownMs);
      }
      const endedCooldown =
        this.lastPlaybackEndedAt !== null
          ? this.lastPlaybackEndedAt + postPlaybackCooldownMs
          : 0;
      if (now < Math.max(cooldownUntil, endedCooldown)) {
        this.hfTimer = setTimeout(tick, VAD_POLL_MS);
        return;
      }

      analyser.getFloatTimeDomainData(buf);
      const level = computeRmsLevel(buf);
      const seg = this.activeSegment;
      const threshold = effectiveThreshold();
      if (level >= threshold) {
        if (!seg) {
          onSpeechStart?.();
          startSegment(now, level);
        } else {
          seg.lastSpeechAt = now;
          seg.voicedMs += VAD_POLL_MS;
          if (level > seg.peakRms) {
            seg.peakRms = level;
          }
          // Hard safety cutoff (Kit live catch): a stuck segment ALWAYS
          // finalizes — an ambient-noise-driven `lastSpeechAt` reset every
          // poll must never hold dictated speech unsent forever.
          if (now - seg.startedAt >= maxUtteranceMs) {
            stopActiveSegment(false);
          }
        }
      } else if (seg) {
        if (now - seg.lastSpeechAt >= silenceMs) {
          stopActiveSegment(false);
        }
      } else {
        // Unvoiced idle: adapt the ambient noise floor. A sub-speech level
        // below the static threshold cannot be speech, so it is safe to fold
        // into the floor (fast up, slow down); a level between the floor and
        // the adaptive threshold is left alone so loud speech never poisons
        // the estimate.
        if (level < speechThreshold) {
          noiseFloor =
            level > noiseFloor
              ? noiseFloor + (level - noiseFloor) * NOISE_RISE_ALPHA
              : noiseFloor + (level - noiseFloor) * NOISE_FALL_ALPHA;
        }
      }
      // 40ms RMS polling: snappy speech onset and silence detection.
      this.hfTimer = setTimeout(tick, VAD_POLL_MS);
    };
    tick();
  }

  stopHandsFreeCall(): void {
    this.stopped = true;
    this.callActive = false;
    this.captureGen++;
    this.micMuted = false;
    this.callSeq++;
    this.lastPlaybackEndedAt = null;
    if (this.hfTimer !== null) {
      clearTimeout(this.hfTimer);
      this.hfTimer = null;
    }
    this.discardSegment(this.activeSegment);
    void this.audioCtx?.close().catch(() => undefined);
    this.audioCtx = null;
    this.teardownMic();
  }

  // Audit #2 P2 (unmount cleanup): full teardown — stops the hands-free VAD
  // loop AND any in-flight push-to-talk MediaRecorder / mic stream, so
  // switching modes or unmounting mid-dictation never leaves the browser mic
  // indicator active. Idempotent and safe to call with nothing running.
  stopAll(): void {
    this.stopHandsFreeCall();
    this.callActive = false;
    this.captureGen++;
    this.micMuted = false;
    this.teardownMic();
  }

  private discardSegment(seg: ActiveSegment | null): void {
    if (!seg) return;
    seg.discarded = true;
    seg.chunks = [];
    const rec = seg.recorder;
    rec.ondataavailable = null;
    rec.onstop = null;
    if (this.activeSegment === seg) this.activeSegment = null;
    if (this.segment === rec) this.segment = null;
    if (rec.state !== "inactive") {
      try {
        rec.stop();
      } catch {
        // ignore
      }
    }
  }

  // Stop every mic track — used on stop AND cancel so the OS mic light goes
  // out every time.
  private teardownMic(): void {
    this.callActive = false;
    this.callSeq++;
    if (this.recorder && this.recorder.state !== "inactive") {
      this.recorder.ondataavailable = null;
      this.recorder.onstop = null;
      try {
        this.recorder.stop();
      } catch {
        // ignore
      }
    }
    this.recorder = null;
    if (this.activeSegment) {
      this.discardSegment(this.activeSegment);
    } else if (this.segment && this.segment.state !== "inactive") {
      this.segment.ondataavailable = null;
      this.segment.onstop = null;
      try {
        this.segment.stop();
      } catch {
        // ignore
      }
    }
    this.segment = null;
    if (this.audioCtx) {
      void this.audioCtx.close().catch(() => undefined);
      this.audioCtx = null;
    }
    if (this.stream) {
      this.stopAllTracks(this.stream);
      this.stream = null;
    }
  }

  private applyMicMuteToStream(stream: MediaStream, muted: boolean): void {
    const tracks =
      typeof stream.getAudioTracks === "function"
        ? stream.getAudioTracks()
        : (stream.getTracks?.().filter((t) => t.kind === "audio") ?? []);
    for (const track of tracks) {
      try {
        track.enabled = !muted;
      } catch {
        // track already ended / read-only in odd browsers: ignore
      }
    }
  }

  private stopAllTracks(stream: MediaStream): void {
    for (const track of stream.getTracks()) {
      try {
        track.stop();
      } catch {
        // ignore
      }
    }
  }
}

// --- shared voice-status probe (dedup across mounted controls) ---------------
//
// Every mounted <VoiceControls /> used to fire its own /api/v1/voice/status
// on mount. When the inspector, the Stage composer, and the Chat composer are
// all on screen that is a burst of identical requests, and a failure (the voice server
// restarting) stuck forever — the UI showed "Voice offline" until a reload.
//
// This tiny store probes once for all subscribers, caches the result, and
// while offline recovers automatically: it re-probes on window `focus` and
// every 45 seconds, so when the voice server comes back up the UI heals itself without
// a full page reload. Pure of React: safe in Node tests.

export const VOICE_STATUS_REPROBE_MS = 45_000;

export interface VoiceProbeHandle {
  /** Latest probe result, or null while unknown. */
  get(): VoiceStatus | null;
  /** Subscribe to every probe result; returns an unsubscribe fn. */
  subscribe(listener: (status: VoiceStatus | null) => void): () => void;
  /** Ask for a fresh probe now (ignores the cache). */
  probe(): Promise<VoiceStatus | null>;
  /** Stop the offline recovery timers (test cleanup). */
  dispose(): void;
}

let sharedProbe: VoiceProbeHandle | null = null;

/** The process-wide probe: one in-flight request shared by all callers. */
export function getSharedVoiceProbe(): VoiceProbeHandle {
  if (sharedProbe === null) sharedProbe = new SharedVoiceProbe();
  return sharedProbe;
}

/** Test hook: forget the singleton so the next call builds a fresh store. */
export function __resetSharedVoiceProbe(): void {
  sharedProbe?.dispose();
  sharedProbe = null;
}

class SharedVoiceProbe implements VoiceProbeHandle {
  private cached: VoiceStatus | null = null;
  private inflight: Promise<VoiceStatus | null> | null = null;
  private listeners = new Set<(status: VoiceStatus | null) => void>();
  private recoveryTimer: ReturnType<typeof setInterval> | null = null;
  private focusBound: (() => void) | null = null;

  get(): VoiceStatus | null {
    return this.cached;
  }

  subscribe(listener: (status: VoiceStatus | null) => void): () => void {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  /**
   * Probe once for everyone: concurrent callers join the same in-flight
   * promise, and a failure is cached as null so the UI shows its quiet chip
   * while recovery probes keep trying.
   */
  probe(): Promise<VoiceStatus | null> {
    if (this.inflight === null) {
      this.inflight = fetchVoiceStatus()
        .then((status) => {
          this.set(status);
          return status;
        })
        .catch(() => {
          this.set(null);
          return null;
        })
        .finally(() => {
          this.inflight = null;
        });
    }
    return this.inflight;
  }

  private set(status: VoiceStatus | null): void {
    this.cached = status;
    for (const l of [...this.listeners]) {
      try {
        l(status);
      } catch {
        // one bad listener must not break the store
      }
    }
    if (status === null || status.available === false) this.ensureRecovery();
    else this.maybeStopRecovery();
  }

  private ensureRecovery(): void {
    if (this.recoveryTimer !== null || typeof window === "undefined") return;
    this.recoveryTimer = setInterval(() => {
      void this.probe();
    }, VOICE_STATUS_REPROBE_MS);
    if (this.focusBound === null) {
      this.focusBound = () => {
        void this.probe();
      };
      window.addEventListener("focus", this.focusBound);
    }
  }

  private maybeStopRecovery(): void {
    // Only stop once the service is confirmed back up.
    if (this.cached === null || this.cached.available === false) return;
    if (this.recoveryTimer !== null) {
      clearInterval(this.recoveryTimer);
      this.recoveryTimer = null;
    }
    if (this.focusBound !== null && typeof window !== "undefined") {
      window.removeEventListener("focus", this.focusBound);
      this.focusBound = null;
    }
  }

  dispose(): void {
    this.listeners.clear();
    if (this.recoveryTimer !== null) {
      clearInterval(this.recoveryTimer);
      this.recoveryTimer = null;
    }
    if (this.focusBound !== null && typeof window !== "undefined") {
      window.removeEventListener("focus", this.focusBound);
      this.focusBound = null;
    }
  }
}
