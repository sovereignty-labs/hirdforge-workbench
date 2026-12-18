// Zero-dependency unified diff parser, inline word-diff engine, and Split view row aligner.

export type DiffFileStatus = "M" | "A" | "D" | "R" | "?";

export interface InlineDiffSpan {
  text: string;
  changed: boolean;
}

export interface DiffLine {
  oldLine: number | null;
  newLine: number | null;
  kind: "ctx" | "add" | "del";
  text: string;
  spans?: InlineDiffSpan[];
  noNewline?: boolean;
}

export interface DiffHunk {
  header: string;
  oldStart: number;
  oldCount: number;
  newStart: number;
  newCount: number;
  contextHeading: string;
  lines: DiffLine[];
}

export interface DiffFile {
  id: string;
  path: string;
  oldPath?: string;
  status: DiffFileStatus;
  section?: "staged" | "unstaged" | "untracked";
  additions: number;
  deletions: number;
  binary: boolean;
  truncated: boolean;
  totalDiffLines: number;
  hunks: DiffHunk[];
}

export interface SplitRow {
  left: DiffLine | null;
  right: DiffLine | null;
}

export interface BackendDiffFileItem {
  path: string;
  old_path?: string;
  status: string;
  section?: "staged" | "unstaged" | "untracked" | string;
  additions: number;
  deletions: number;
  binary: boolean;
  truncated: boolean;
  diff: string;
}

export interface HunkGap {
  /** 1-based start line in the new file. */
  newStart: number;
  /** 1-based inclusive end line in the new file. */
  newEnd: number;
  /** Corresponding 1-based start line in the old file (null when unavailable). */
  oldStart: number | null;
  count: number;
}

const HUNK_HEADER_RE = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(.*)$/;
const WORD_TOKEN_RE = /[A-Za-z0-9_]+|\s+|[^\sA-Za-z0-9_]/g;
const MAX_INLINE_LINE_LEN = 1200;
const MAX_INLINE_TOKENS = 220;

function unquoteGitPath(raw: string): string {
  const trimmed = raw.trim();
  if (trimmed.length >= 2 && trimmed.startsWith('"') && trimmed.endsWith('"')) {
    return trimmed
      .slice(1, -1)
      .replace(/\\"/g, '"')
      .replace(/\\\\/g, "\\")
      .replace(/\\t/g, "\t")
      .replace(/\\n/g, "\n");
  }
  return trimmed;
}

function stripDiffPrefix(p: string): string {
  const unquoted = unquoteGitPath(p);
  if (unquoted.startsWith("a/") || unquoted.startsWith("b/")) {
    return unquoted.slice(2);
  }
  return unquoted;
}

function parseDiffGitPaths(line: string): { oldPath: string; newPath: string } | null {
  const rest = line.slice("diff --git ".length);
  if (rest.startsWith('"')) {
    // Parse two quoted paths or quoted + unquoted.
    const match = rest.match(/^"((?:[^"\\]|\\.)+)"\s+(?:"((?:[^"\\]|\\.)+)"|(\S+))$/);
    if (!match) return null;
    const rawOld = `"${match[1]}"`;
    const rawNew = match[2] !== undefined ? `"${match[2]}"` : (match[3] ?? "");
    return { oldPath: stripDiffPrefix(rawOld), newPath: stripDiffPrefix(rawNew) };
  }
  const sep = rest.indexOf(" b/");
  if (sep > 0) {
    return {
      oldPath: stripDiffPrefix(rest.slice(0, sep)),
      newPath: stripDiffPrefix(rest.slice(sep + 1)),
    };
  }
  const parts = rest.split(" ");
  if (parts.length >= 2) {
    return {
      oldPath: stripDiffPrefix(parts[0]!),
      newPath: stripDiffPrefix(parts.slice(1).join(" ")),
    };
  }
  return null;
}

function normalizeStatus(raw: string | undefined): DiffFileStatus {
  switch (raw) {
    case "A":
    case "D":
    case "R":
    case "?":
    case "M":
      return raw;
    default:
      return "M";
  }
}

function mergeSpans(spans: InlineDiffSpan[]): InlineDiffSpan[] {
  const out: InlineDiffSpan[] = [];
  for (const sp of spans) {
    if (sp.text === "") continue;
    const prev = out[out.length - 1];
    if (prev && prev.changed === sp.changed) {
      prev.text += sp.text;
    } else {
      out.push({ text: sp.text, changed: sp.changed });
    }
  }
  return out;
}

/**
 * Computes subtle inline word/token diff spans between a paired deleted and added line.
 * Returns undefined spans when lines are identical or completely dissimilar (so full-line
 * tinting stays clean without noisy highlighting).
 */
export function computeInlineDiff(
  oldText: string,
  newText: string,
): { oldSpans?: InlineDiffSpan[]; newSpans?: InlineDiffSpan[] } {
  if (oldText === newText || oldText === "" || newText === "") {
    return {};
  }
  if (oldText.length > MAX_INLINE_LINE_LEN || newText.length > MAX_INLINE_LINE_LEN) {
    return computePrefixSuffixSpans(oldText, newText);
  }

  const a = oldText.match(WORD_TOKEN_RE) ?? [];
  const b = newText.match(WORD_TOKEN_RE) ?? [];
  if (a.length === 0 || b.length === 0) {
    return {};
  }

  // Trim identical prefix & suffix tokens first so LCS only runs on the changed core.
  let prefix = 0;
  const minLen = Math.min(a.length, b.length);
  while (prefix < minLen && a[prefix] === b[prefix]) {
    prefix++;
  }
  let suffix = 0;
  while (
    suffix < minLen - prefix &&
    a[a.length - 1 - suffix] === b[b.length - 1 - suffix]
  ) {
    suffix++;
  }

  const midA = a.slice(prefix, a.length - suffix);
  const midB = b.slice(prefix, b.length - suffix);

  if (midA.length > MAX_INLINE_TOKENS || midB.length > MAX_INLINE_TOKENS) {
    return computePrefixSuffixSpans(oldText, newText);
  }

  const m = midA.length;
  const n = midB.length;
  const dp = new Uint16Array((m + 1) * (n + 1));
  const stride = n + 1;
  for (let i = m - 1; i >= 0; i--) {
    const row = i * stride;
    const nextRow = (i + 1) * stride;
    for (let j = n - 1; j >= 0; j--) {
      if (midA[i] === midB[j]) {
        dp[row + j] = dp[nextRow + j + 1]! + 1;
      } else {
        const down = dp[nextRow + j]!;
        const right = dp[row + j + 1]!;
        dp[row + j] = down >= right ? down : right;
      }
    }
  }

  const oldSpans: InlineDiffSpan[] = [];
  const newSpans: InlineDiffSpan[] = [];

  if (prefix > 0) {
    const pre = a.slice(0, prefix).join("");
    oldSpans.push({ text: pre, changed: false });
    newSpans.push({ text: pre, changed: false });
  }

  let i = 0;
  let j = 0;
  let unchangedChars = prefix > 0 ? a.slice(0, prefix).join("").length : 0;
  while (i < m && j < n) {
    if (midA[i] === midB[j]) {
      oldSpans.push({ text: midA[i]!, changed: false });
      newSpans.push({ text: midB[j]!, changed: false });
      unchangedChars += midA[i]!.length;
      i++;
      j++;
    } else if (dp[(i + 1) * stride + j]! >= dp[i * stride + j + 1]!) {
      oldSpans.push({ text: midA[i]!, changed: true });
      i++;
    } else {
      newSpans.push({ text: midB[j]!, changed: true });
      j++;
    }
  }
  while (i < m) {
    oldSpans.push({ text: midA[i]!, changed: true });
    i++;
  }
  while (j < n) {
    newSpans.push({ text: midB[j]!, changed: true });
    j++;
  }

  if (suffix > 0) {
    const suf = a.slice(a.length - suffix).join("");
    oldSpans.push({ text: suf, changed: false });
    newSpans.push({ text: suf, changed: false });
    unchangedChars += suf.length;
  }

  // Require meaningful overlap so completely unrelated lines aren't over-highlighted.
  const maxChars = Math.max(oldText.length, newText.length);
  if (unchangedChars === 0 || unchangedChars / maxChars < 0.2) {
    return {};
  }

  const mergedOld = mergeSpans(oldSpans);
  const mergedNew = mergeSpans(newSpans);
  const oldHasChange = mergedOld.some((s) => s.changed);
  const newHasChange = mergedNew.some((s) => s.changed);
  return {
    oldSpans: oldHasChange ? mergedOld : undefined,
    newSpans: newHasChange ? mergedNew : undefined,
  };
}

function computePrefixSuffixSpans(
  oldText: string,
  newText: string,
): { oldSpans?: InlineDiffSpan[]; newSpans?: InlineDiffSpan[] } {
  let pre = 0;
  const minLen = Math.min(oldText.length, newText.length);
  while (pre < minLen && oldText[pre] === newText[pre]) pre++;
  let suf = 0;
  while (
    suf < minLen - pre &&
    oldText[oldText.length - 1 - suf] === newText[newText.length - 1 - suf]
  ) {
    suf++;
  }
  if (pre + suf === 0 || (pre + suf) / Math.max(oldText.length, newText.length) < 0.2) {
    return {};
  }
  const oldSpans = mergeSpans([
    { text: oldText.slice(0, pre), changed: false },
    { text: oldText.slice(pre, oldText.length - suf), changed: true },
    { text: oldText.slice(oldText.length - suf), changed: false },
  ]);
  const newSpans = mergeSpans([
    { text: newText.slice(0, pre), changed: false },
    { text: newText.slice(pre, newText.length - suf), changed: true },
    { text: newText.slice(newText.length - suf), changed: false },
  ]);
  return {
    oldSpans: oldSpans.some((s) => s.changed) ? oldSpans : undefined,
    newSpans: newSpans.some((s) => s.changed) ? newSpans : undefined,
  };
}

function annotateHunkInlineDiffs(lines: DiffLine[]): void {
  let idx = 0;
  while (idx < lines.length) {
    if (lines[idx]!.kind !== "del") {
      idx++;
      continue;
    }
    const delStart = idx;
    while (idx < lines.length && lines[idx]!.kind === "del") idx++;
    const delEnd = idx;
    const addStart = idx;
    while (idx < lines.length && lines[idx]!.kind === "add") idx++;
    const addEnd = idx;

    const pairs = Math.min(delEnd - delStart, addEnd - addStart);
    for (let k = 0; k < pairs; k++) {
      const delLine = lines[delStart + k]!;
      const addLine = lines[addStart + k]!;
      const { oldSpans, newSpans } = computeInlineDiff(delLine.text, addLine.text);
      if (oldSpans) delLine.spans = oldSpans;
      if (newSpans) addLine.spans = newSpans;
    }
  }
}

/**
 * Parses a standard git unified diff string (one or multiple files) into structured DiffFile entries.
 */
export function parseUnifiedDiff(
  raw: string,
  defaults?: {
    path?: string;
    oldPath?: string;
    status?: DiffFileStatus;
    section?: "staged" | "unstaged" | "untracked";
    binary?: boolean;
    truncated?: boolean;
  },
): DiffFile[] {
  const normalized = raw.replace(/\r\n/g, "\n");
  if (normalized.trim() === "") {
    return [];
  }

  const rawLines = normalized.split("\n");
  if (rawLines.length > 0 && rawLines[rawLines.length - 1] === "") {
    rawLines.pop();
  }

  const files: DiffFile[] = [];
  let cur: DiffFile | null = null;
  let curHunk: DiffHunk | null = null;
  let oldCursor = 0;
  let newCursor = 0;

  const finalizeFile = (f: DiffFile): void => {
    let totalLines = 0;
    for (const h of f.hunks) {
      annotateHunkInlineDiffs(h.lines);
      totalLines += h.lines.length;
    }
    f.totalDiffLines = totalLines;
    if (f.oldPath && f.oldPath === f.path) {
      delete f.oldPath;
    }
    f.id = `${f.section ? `${f.section}:` : ""}${f.path}`;
  };

  const ensureCurrentFile = (): DiffFile => {
    if (cur !== null) return cur;
    cur = {
      id: "",
      path: defaults?.path ?? "",
      oldPath: defaults?.oldPath,
      status: defaults?.status ?? "M",
      section: defaults?.section,
      additions: 0,
      deletions: 0,
      binary: defaults?.binary ?? false,
      truncated: defaults?.truncated ?? false,
      totalDiffLines: 0,
      hunks: [],
    };
    files.push(cur);
    return cur;
  };

  for (let i = 0; i < rawLines.length; i++) {
    const line = rawLines[i]!;

    if (line.startsWith("diff --git ")) {
      if (cur !== null) finalizeFile(cur);
      curHunk = null;
      const parsed = parseDiffGitPaths(line);
      cur = {
        id: "",
        path: parsed?.newPath ?? defaults?.path ?? "",
        oldPath:
          parsed && parsed.oldPath !== parsed.newPath
            ? parsed.oldPath
            : defaults?.oldPath,
        status: defaults?.status ?? "M",
        section: defaults?.section,
        additions: 0,
        deletions: 0,
        binary: defaults?.binary ?? false,
        truncated: defaults?.truncated ?? false,
        totalDiffLines: 0,
        hunks: [],
      };
      files.push(cur);
      continue;
    }

    if (curHunk === null) {
      if (line.startsWith("new file mode ")) {
        const f = ensureCurrentFile();
        if (f.status !== "?") f.status = "A";
        continue;
      }
      if (line.startsWith("deleted file mode ")) {
        ensureCurrentFile().status = "D";
        continue;
      }
      if (line.startsWith("rename from ")) {
        const f = ensureCurrentFile();
        f.oldPath = unquoteGitPath(line.slice("rename from ".length));
        f.status = "R";
        continue;
      }
      if (line.startsWith("rename to ")) {
        const f = ensureCurrentFile();
        f.path = unquoteGitPath(line.slice("rename to ".length));
        f.status = "R";
        continue;
      }
      if (line.startsWith("Binary files ") || line === "GIT binary patch") {
        ensureCurrentFile().binary = true;
        continue;
      }
      if (line.startsWith("--- ")) {
        const f = ensureCurrentFile();
        const target = line.slice(4).trim();
        if (target === "/dev/null") {
          if (f.status !== "?") f.status = "A";
        } else if (!f.oldPath && f.path === "") {
          f.oldPath = stripDiffPrefix(target);
        }
        continue;
      }
      if (line.startsWith("+++ ")) {
        const f = ensureCurrentFile();
        const target = line.slice(4).trim();
        if (target === "/dev/null") {
          f.status = "D";
        } else if (f.path === "") {
          f.path = stripDiffPrefix(target);
        }
        continue;
      }
    }

    const hunkMatch = line.match(HUNK_HEADER_RE);
    if (hunkMatch) {
      const f = ensureCurrentFile();
      const oldStart = Number.parseInt(hunkMatch[1]!, 10);
      const oldCount = hunkMatch[2] !== undefined ? Number.parseInt(hunkMatch[2], 10) : 1;
      const newStart = Number.parseInt(hunkMatch[3]!, 10);
      const newCount = hunkMatch[4] !== undefined ? Number.parseInt(hunkMatch[4], 10) : 1;
      const contextHeading = (hunkMatch[5] ?? "").trim();
      curHunk = {
        header: line,
        oldStart,
        oldCount,
        newStart,
        newCount,
        contextHeading,
        lines: [],
      };
      f.hunks.push(curHunk);
      oldCursor = oldStart;
      newCursor = newStart;
      continue;
    }

    if (curHunk !== null && cur !== null) {
      if (line.startsWith("+")) {
        curHunk.lines.push({
          oldLine: null,
          newLine: newCursor++,
          kind: "add",
          text: line.slice(1),
        });
        cur.additions += 1;
      } else if (line.startsWith("-")) {
        curHunk.lines.push({
          oldLine: oldCursor++,
          newLine: null,
          kind: "del",
          text: line.slice(1),
        });
        cur.deletions += 1;
      } else if (line.startsWith(" ")) {
        curHunk.lines.push({
          oldLine: oldCursor++,
          newLine: newCursor++,
          kind: "ctx",
          text: line.slice(1),
        });
      } else if (line.startsWith("\\ No newline at end of file")) {
        const last = curHunk.lines[curHunk.lines.length - 1];
        if (last) last.noNewline = true;
      } else if (line === "") {
        // Git sometimes omits the leading space on blank context lines in patched/trimmed input.
        curHunk.lines.push({
          oldLine: oldCursor++,
          newLine: newCursor++,
          kind: "ctx",
          text: "",
        });
      }
    }
  }

  if (cur !== null) finalizeFile(cur);
  return files;
}

/**
 * Converts structured backend `files` items from `GET /api/v1/threads/{id}/diff?scope=...`
 * into rich parsed DiffFile entries with hunks, inline word-diff spans, and accurate counts.
 */
export function parseStructuredDiffFiles(items: BackendDiffFileItem[]): DiffFile[] {
  return items.map((item, idx) => {
    const section =
      item.section === "staged" || item.section === "unstaged" || item.section === "untracked"
        ? item.section
        : undefined;
    const status = normalizeStatus(item.status);
    const parsed = item.diff
      ? parseUnifiedDiff(item.diff, {
          path: item.path,
          oldPath: item.old_path,
          status,
          section,
          binary: item.binary,
          truncated: item.truncated,
        })
      : [];
    const first = parsed[0];
    const hunks = first ? first.hunks : [];
    const totalDiffLines = first ? first.totalDiffLines : 0;
    return {
      id: `${section ? `${section}:` : ""}${item.path}#${idx}`,
      path: item.path,
      oldPath: item.old_path && item.old_path !== item.path ? item.old_path : undefined,
      status,
      section,
      additions: item.additions,
      deletions: item.deletions,
      binary: item.binary || Boolean(first?.binary),
      truncated: item.truncated,
      totalDiffLines,
      hunks,
    };
  });
}

/**
 * Fallback parser for legacy responses (when backend returns only staged/unstaged/untracked strings).
 */
export function parseLegacyDiffPayload(payload: {
  staged: string;
  unstaged: string;
  untracked: string;
}): DiffFile[] {
  const out: DiffFile[] = [];
  if (payload.staged.trim() !== "") {
    out.push(...parseUnifiedDiff(payload.staged, { section: "staged" }));
  }
  if (payload.unstaged.trim() !== "") {
    out.push(...parseUnifiedDiff(payload.unstaged, { section: "unstaged" }));
  }
  if (payload.untracked.trim() !== "") {
    for (const rawPath of payload.untracked.split("\n")) {
      const p = rawPath.trim();
      if (!p) continue;
      out.push({
        id: `untracked:${p}`,
        path: p,
        status: "?",
        section: "untracked",
        additions: 0,
        deletions: 0,
        binary: false,
        truncated: false,
        totalDiffLines: 0,
        hunks: [],
      });
    }
  }
  return out;
}

/**
 * Aligns a hunk's lines into left/right pairs for side-by-side Split view.
 */
export function buildSplitRows(hunk: DiffHunk): SplitRow[] {
  const rows: SplitRow[] = [];
  const lines = hunk.lines;
  let i = 0;
  while (i < lines.length) {
    const ln = lines[i]!;
    if (ln.kind === "ctx") {
      rows.push({ left: ln, right: ln });
      i++;
      continue;
    }
    const dels: DiffLine[] = [];
    while (i < lines.length && lines[i]!.kind === "del") {
      dels.push(lines[i]!);
      i++;
    }
    const adds: DiffLine[] = [];
    while (i < lines.length && lines[i]!.kind === "add") {
      adds.push(lines[i]!);
      i++;
    }
    const maxRun = Math.max(dels.length, adds.length);
    for (let k = 0; k < maxRun; k++) {
      rows.push({
        left: dels[k] ?? null,
        right: adds[k] ?? null,
      });
    }
  }
  return rows;
}

/**
 * Computes the expandable unchanged-line gap before hunk `hunkIndex` in a file.
 * Returns null if there are no hidden lines before this hunk (or for deleted/new files).
 */
export function computeGapBeforeHunk(
  file: DiffFile,
  hunkIndex: number,
): HunkGap | null {
  if (file.status === "D" || file.status === "A" || file.status === "?" || file.binary) {
    return null;
  }
  const hunk = file.hunks[hunkIndex];
  if (!hunk || hunk.newStart <= 1) return null;

  if (hunkIndex === 0) {
    const count = hunk.newStart - 1;
    if (count <= 0) return null;
    const oldStart = hunk.oldStart > count ? hunk.oldStart - count : 1;
    return { newStart: 1, newEnd: hunk.newStart - 1, oldStart, count };
  }

  const prev = file.hunks[hunkIndex - 1]!;
  const prevNewEnd = prev.newCount === 0 ? prev.newStart : prev.newStart + prev.newCount - 1;
  const gapStart = prevNewEnd + 1;
  const gapEnd = hunk.newStart - 1;
  const count = gapEnd - gapStart + 1;
  if (count <= 0) return null;
  const prevOldEnd = prev.oldCount === 0 ? prev.oldStart : prev.oldStart + prev.oldCount - 1;
  return {
    newStart: gapStart,
    newEnd: gapEnd,
    oldStart: prevOldEnd + 1,
    count,
  };
}
