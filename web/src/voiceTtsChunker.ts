// Sentence-pipelined TTS chunking (feat/voice-pipelined-tts).
//
// Pure, DOM-free sentence chunker for TTS playback. Splits cleaned speech
// text into a COMPACT first chunk (minimal Time-To-First-Audio) plus
// naturally packed subsequent chunks (smooth prosody, low request overhead),
// without ever splitting inside decimals (`8.3s`), IP addresses
// (`192.0.2.11`), semver/versions (`v0.1.0-alpha`), URLs (`https://...`), or
// common abbreviations (`e.g.`, `i.e.`, `Dr.`, ...).
//
// The voiceClient playback controller consumes these chunks with strict
// prefetch-1 concurrency; this module stays pure so it is trivially
// unit-testable in Node.

export interface SplitTtsSentencesOptions {
  /** Target max length of the FIRST chunk (TTFA-critical). Default 120. */
  firstMaxChars?: number;
  /** Max length of each subsequent packed chunk. Default 220. */
  maxChars?: number;
}

const DEFAULT_FIRST_MAX_CHARS = 120;
const DEFAULT_MAX_CHARS = 220;
// Input at or below this length is spoken as ONE single sentence: a single
// TTS request with zero extra round-trip overhead.
const SHORT_INPUT_CHARS = 140;
// Unicode-aware speech-content check (letters or numbers in any script).
const HAS_SPEECH_RE = /[\p{L}\p{N}]/u;

// Titles/abbreviations whose trailing dot never ends a sentence.
const ABBREVIATIONS = new Set([
  "e.g",
  "eg",
  "i.e",
  "ie",
  "dr",
  "mr",
  "mrs",
  "ms",
  "vs",
  "etc",
  "prof",
  "sr",
  "jr",
  "st",
  "inc",
  "ltd",
  "fig",
  "approx",
  "dept",
  "est",
]);

function clampBudget(value: number | undefined, fallback: number): number {
  if (value === undefined || !Number.isFinite(value)) return fallback;
  return Math.max(20, Math.floor(value));
}

// Split on line/paragraph breaks first and collapse horizontal whitespace
// (`[ \t]+` / other non-newline whitespace) inside each paragraph so paragraph
// boundaries stay intact as natural sentence boundaries.
function normalizeParagraphs(text: string): string[] {
  return text
    .replace(/\r\n?/g, "\n")
    .split(/\n+/)
    .map((line) => line.replace(/[ \t\f\v]+/g, " ").trim())
    .filter((line) => line !== "");
}

// True when the terminator run starting at `dotIdx` must NOT be treated as a
// sentence boundary: decimals/IPs/semver (digit . digit), known
// abbreviations (`Dr.`, `e.g.`), or anything inside a URL token.
function isProtectedBoundary(
  s: string,
  dotIdx: number,
  termLen: number,
): boolean {
  const before = s.slice(0, dotIdx);
  const afterIdx = dotIdx + termLen;
  const beforeChar = before[before.length - 1];
  const afterChar = s[afterIdx];
  const term = s.slice(dotIdx, afterIdx);

  // Decimal / IP / semver: `8.3s`, `192.0.2.11`, `v0.1.0` — digit . digit.
  if (
    term.startsWith(".") &&
    beforeChar !== undefined &&
    beforeChar >= "0" &&
    beforeChar <= "9" &&
    afterChar !== undefined &&
    afterChar >= "0" &&
    afterChar <= "9"
  ) {
    return true;
  }

  // Common abbreviation immediately before the dot (`Dr. Smith`, `etc.`).
  const tokenMatch = before.match(/[A-Za-z][A-Za-z.]*$/);
  if (tokenMatch !== null) {
    const token = tokenMatch[0].replace(/\.$/, "").toLowerCase();
    if (ABBREVIATIONS.has(token)) return true;
  }

  // URLs: any dot inside a whitespace-delimited token containing "://"
  // never splits.
  const ws = before.lastIndexOf(" ");
  const token = ws === -1 ? before : before.slice(ws + 1);
  if (token.includes("://")) return true;

  return false;
}

// Split normalized text into sentences, keeping terminators and trailing
// closing quotes/brackets/parens attached.
function splitSentences(s: string): string[] {
  const out: string[] = [];
  let start = 0;
  const re = /([.!?]+)(["'”’)\]]*)/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(s)) !== null) {
    const termEnd = m.index + m[0].length;
    const next = s[termEnd];
    // Only split when the terminator (+ optional closing quote/paren) is
    // followed by a space or end of text.
    if (next !== undefined && next !== " ") continue;
    if (isProtectedBoundary(s, m.index, m[1].length)) continue;
    const sentence = s.slice(start, termEnd).trim();
    if (sentence !== "") out.push(sentence);
    start = termEnd;
    while (s[start] === " ") start++;
    re.lastIndex = start;
  }
  const tail = s.slice(start).trim();
  if (tail !== "") out.push(tail);
  return out.filter((x) => x !== "" && HAS_SPEECH_RE.test(x));
}

function isHighSurrogate(code: number): boolean {
  return code >= 0xd800 && code <= 0xdbff;
}

function isLowSurrogate(code: number): boolean {
  return code >= 0xdc00 && code <= 0xdfff;
}

// Never slice in the middle of a UTF-16 surrogate pair; step back by 1 (or
// forward by 1 if cut === 1) so no chunk starts or ends with a lone surrogate.
function adjustForSurrogatePair(s: string, cut: number): number {
  if (
    cut > 0 &&
    cut < s.length &&
    isHighSurrogate(s.charCodeAt(cut - 1)) &&
    isLowSurrogate(s.charCodeAt(cut))
  ) {
    return cut === 1 ? cut + 1 : cut - 1;
  }
  return cut;
}

function stepBackCodePoint(s: string, offset: number): number {
  if (offset <= 0) return 0;
  if (
    offset >= 2 &&
    isLowSurrogate(s.charCodeAt(offset - 1)) &&
    isHighSurrogate(s.charCodeAt(offset - 2))
  ) {
    return offset - 2;
  }
  return offset - 1;
}

// Find a cut offset <= `limit` for `s` (already trimmed), preferring a clause
// boundary (comma/semicolon), then a word boundary, then a raw slice at
// `limit`. Guarantees head.length <= limit and strict forward progress.
function findSplitCut(s: string, limit: number): number {
  const window = s.slice(0, limit);
  const comma = window.lastIndexOf(",");
  if (comma > 0) return comma + 1;
  const semi = window.lastIndexOf(";");
  if (semi > 0) return semi + 1;
  const space = s.lastIndexOf(" ", limit);
  if (space > 0) return space;
  return limit;
}

// Choose a cut <= `limit` that respects UTF-16 surrogate pairs and avoids
// leaving a punctuation-only remainder (which would be dropped by the speech
// filter) whenever stepping back keeps speech content in both head and tail.
function chooseSafeSplitCut(s: string, limit: number): number {
  let cut = adjustForSurrogatePair(s, findSplitCut(s, limit));
  const tail = s.slice(cut).trim();
  if (tail !== "" && !HAS_SPEECH_RE.test(tail)) {
    let probe = cut;
    while (probe > 0) {
      probe = stepBackCodePoint(s, probe);
      if (probe <= 0) break;
      const candidateHead = s.slice(0, probe).trim();
      const candidateTail = s.slice(probe).trim();
      if (
        candidateHead !== "" &&
        HAS_SPEECH_RE.test(candidateHead) &&
        HAS_SPEECH_RE.test(candidateTail)
      ) {
        cut = probe;
        break;
      }
    }
  }
  return cut;
}

// Cut `sentence` so the returned head is at most `limit` chars, preferring a
// clause boundary (comma/semicolon), then a word boundary, then a raw cut.
// Returns [head, rest] (rest is "" when nothing left).
function splitCompact(sentence: string, limit: number): [string, string] {
  const trimmed = sentence.trim();
  if (trimmed.length <= limit) return [trimmed, ""];
  const cut = chooseSafeSplitCut(trimmed, limit);
  const head = trimmed.slice(0, cut).trim();
  const rest = trimmed.slice(cut).trim();
  return [head, rest];
}

// Hard-split one oversized sentence so NO piece exceeds `limit`: clause
// boundaries first, then word boundaries, then a raw cut.
function hardSplitSentence(sentence: string, limit: number): string[] {
  const parts: string[] = [];
  let rest = sentence.trim();
  while (rest.length > limit) {
    const cut = chooseSafeSplitCut(rest, limit);
    const head = rest.slice(0, cut).trim();
    if (head !== "") parts.push(head);
    rest = rest.slice(cut).trimStart();
  }
  if (rest !== "") parts.push(rest);
  return parts.filter((p) => p !== "" && HAS_SPEECH_RE.test(p));
}

/**
 * Split text into TTS playback chunks:
 * - `[]` for empty/whitespace-only input.
 * - `[trimmed]` for short input (<= 140 chars by default, or <= min budget
 *   when custom budgets are provided): one request, zero extra overhead.
 * - Otherwise a COMPACT first chunk (<= firstMaxChars, default 120 — hard
 *   split on clause/comma/word/raw boundary when the first sentence is long)
 *   followed by chunks packing whole sentences (and any split remainder of
 *   the first sentence) up to maxChars (default 220).
 * Never splits inside decimals, IPs, semver, URLs, or abbreviations.
 */
export function splitTtsSentences(
  text: string,
  opts?: SplitTtsSentencesOptions,
): string[] {
  const firstMax = clampBudget(opts?.firstMaxChars, DEFAULT_FIRST_MAX_CHARS);
  const maxChars = clampBudget(opts?.maxChars, DEFAULT_MAX_CHARS);
  const trimmed = text.trim();
  if (trimmed === "" || !HAS_SPEECH_RE.test(trimmed)) return [];

  const paragraphs = normalizeParagraphs(trimmed);
  if (paragraphs.length === 0) return [];
  const joined = paragraphs.join(" ");
  const hasCustomBudgets =
    opts?.firstMaxChars !== undefined || opts?.maxChars !== undefined;
  const shortFastPathLimit = hasCustomBudgets
    ? Math.min(firstMax, maxChars)
    : SHORT_INPUT_CHARS;
  // Short input fast-path: single chunk when there is only one paragraph (or
  // when every short paragraph already ends in terminal punctuation so
  // joining does not fuse a heading into the following sentence).
  const allEndedWithPunct = paragraphs.every((p) =>
    /[.!?]["'”’)\]]*$/.test(p),
  );
  if (
    joined.length <= shortFastPathLimit &&
    (paragraphs.length === 1 || allEndedWithPunct)
  ) {
    return [joined];
  }

  const sentences: string[] = [];
  for (const para of paragraphs) {
    sentences.push(...splitSentences(para));
  }
  if (sentences.length === 0) return [];
  if (sentences.length === 1 && sentences[0].length <= shortFastPathLimit) {
    return [sentences[0]];
  }

  const chunks: string[] = [];
  const remaining = sentences.slice(1);
  // First chunk stays compact for minimal TTFA: whole first sentence when it
  // fits, otherwise a hard clause/word/raw split of it — feeding any
  // remainder back into the packing loop so no words are ever lost.
  let first = sentences[0];
  if (first.length > firstMax) {
    const [head, rest] = splitCompact(first, firstMax);
    first = head;
    if (rest !== "") remaining.unshift(rest);
  }
  if (first !== "" && HAS_SPEECH_RE.test(first)) {
    chunks.push(first);
  }

  // Pack the remaining sentences (plus any split tail of sentence 0) up to
  // maxChars for smooth prosody.
  let current = "";
  for (const sentence of remaining) {
    if (sentence.length > maxChars) {
      if (current !== "") {
        chunks.push(current);
        current = "";
      }
      chunks.push(...hardSplitSentence(sentence, maxChars));
      continue;
    }
    if (current === "") {
      current = sentence;
      continue;
    }
    if (current.length + 1 + sentence.length <= maxChars) {
      current = `${current} ${sentence}`;
    } else {
      chunks.push(current);
      current = sentence;
    }
  }
  if (current !== "") chunks.push(current);
  return chunks.filter((c) => c !== "" && HAS_SPEECH_RE.test(c));
}
