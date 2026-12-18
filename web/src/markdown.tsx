// A deliberately small markdown renderer for assistant text (Task 9.5).
//
// No dependency, and the safety is structural: the parser emits React
// elements and string children — React escapes every character, so no
// untrusted text can ever become HTML. That is why there is no
// dangerouslySetInnerHTML and no sanitizer here: there is nothing to
// sanitize. Links are the one place a string becomes behavior, so hrefs
// are allow-listed to absolute http(s); anything else (javascript:,
// data:, relative) renders as literal text, never a click target.
//
// The supported subset is what a coding agent actually emits: fenced code
// blocks, ATX headings, bulleted/numbered lists, bold/italic, inline code,
// and links. Unknown syntax is not an error — it is text, shown as written.
//
// Performance (Wave 2B): the inline parser is a single combined global
// regex scanned with exec/lastIndex — O(N) over the text with one match
// per construct instead of four anchored regexes plus a full-text slice
// per character (the old shape was O(N²) time and allocation on every
// streaming frame). Block-level rendering is memoized per block: while a
// message streams, growing text re-renders only the trailing block, and
// completed block trees are reused untouched.

import { memo, type ReactNode } from "react";
import { CopyButton } from "./ui";

// One combined scanner source: code, bold, italic, link. The alternation
// order matters — bold before italic (`**x**` must win over `*x*` +
// leftover). Code is intentionally non-nestable and never contains a
// backtick; bold/italic contents exclude their own delimiter, exactly as
// the old anchored regexes did.
const inlineReSrc =
  /`([^`]+)`|\*\*([^*]+)\*\*|\*([^*]+)\*|\[([^\]]+)\]\(([^)\s]+)\)/.source;

function isHttpUrl(url: string): boolean {
  return /^https?:\/\//i.test(url);
}

function parseInline(text: string, keyBase: string): ReactNode[] {
  const nodes: ReactNode[] = [];
  let buf = "";
  let k = 0;
  const flush = (): void => {
    if (buf !== "") {
      nodes.push(buf);
      buf = "";
    }
  };
  // A fresh global regex per call: bold/italic recurse into parseInline,
  // and sharing one module-level lastIndex across a nested call would
  // rewind the outer scan (infinite loop). One regex allocation per block
  // is negligible; the scan itself is still O(N).
  const inlineRe = new RegExp(inlineReSrc, "g");
  let last = 0;
  let m: RegExpExecArray | null;
  while ((m = inlineRe.exec(text)) !== null) {
    const start = m.index;
    if (start > last) buf += text.slice(last, start);
    const key = `${keyBase}-${k++}`;
    if (m[1] !== undefined) {
      // `code`
      flush();
      nodes.push(
        <code key={key} className="md-code">
          {m[1]}
        </code>,
      );
    } else if (m[2] !== undefined) {
      // **bold**
      flush();
      nodes.push(<strong key={key}>{parseInline(m[2], key + "b")}</strong>);
    } else if (m[3] !== undefined) {
      // *italic*
      flush();
      nodes.push(<em key={key}>{parseInline(m[3], key + "i")}</em>);
    } else {
      // [label](url) — allow-listed to absolute http(s); anything else is
      // literal text, never a click target.
      const url = m[5];
      if (isHttpUrl(url)) {
        flush();
        nodes.push(
          <a
            key={key}
            href={url}
            target="_blank"
            rel="noreferrer noopener"
            className="md-link"
          >
            {m[4]}
          </a>,
        );
      } else {
        buf += m[0];
      }
    }
    last = m.index + m[0].length;
  }
  if (last < text.length) buf += text.slice(last);
  flush();
  return nodes;
}

const fence = /^```(\S*)\s*$/;
const closingFence = /^```\s*$/;
const heading = /^(#{1,6})\s+(.*)$/;
const bullet = /^[-*]\s+(.*)$/;
const numbered = /^\d+\.\s+(.*)$/;

// One line parsed at block level. `null` means "not a block opener" — the
// caller then treats the line as paragraph continuation.
type ParsedLine =
  | { kind: "blank" }
  | { kind: "fence"; lang: string }
  | { kind: "heading"; level: 1 | 2 | 3 | 4; content: string }
  | { kind: "bullet"; content: string }
  | { kind: "numbered"; content: string }
  | { kind: "text"; content: string }
  | null;

function classify(line: string): ParsedLine {
  if (line.trim() === "") return { kind: "blank" };
  const f = line.match(fence);
  if (f) return { kind: "fence", lang: f[1] || "text" };
  const h = line.match(heading);
  if (h) {
    return {
      kind: "heading",
      level: Math.min(4, h[1].length) as 1 | 2 | 3 | 4,
      content: h[2],
    };
  }
  const b = line.match(bullet);
  if (b) return { kind: "bullet", content: b[1] };
  const n = line.match(numbered);
  if (n) return { kind: "numbered", content: n[1] };
  return { kind: "text", content: line };
}

function isParaContinuation(line: string): boolean {
  // Inside a paragraph, only a blank line or a fence opener interrupts;
  // heading/bullet/numbered lines continue the paragraph, as before.
  return line.trim() === "" || fence.test(line);
}

// GFM pipe tables. A table is a header row, a separator row of dashes with
// optional : colons for alignment, then body rows. Cells split on pipes that
// are not escaped with a backslash and not inside a code span; \| is
// unescaped to a literal pipe in the cell text.
const tableSepRe = /^:?-{3,}:?$/;
const tableAlignRe = /^(:?)-+(:?)$/;

function isTableDivider(line: string): boolean {
  const cells = splitTableRow(line);
  return cells.length > 0 && cells.every((c) => tableSepRe.test(c.trim()));
}

/** Split one pipe-table row into raw cell strings. */
function splitTableRow(line: string): string[] {
  let s = line.trim();
  if (s.startsWith("|")) s = s.slice(1);
  if (s.endsWith("|") && !s.endsWith("\\|")) s = s.slice(0, -1);
  const cells: string[] = [];
  let buf = "";
  let inCode = false;
  for (let i = 0; i < s.length; i++) {
    const ch = s[i];
    if (ch === "\\" && s[i + 1] === "|") {
      buf += "|";
      i += 1;
      continue;
    }
    if (ch === "`") {
      inCode = !inCode;
      buf += ch;
      continue;
    }
    if (ch === "|" && !inCode) {
      cells.push(buf);
      buf = "";
      continue;
    }
    buf += ch;
  }
  cells.push(buf);
  return cells;
}

function tableAlignments(dividerLine: string): (("left" | "center" | "right") | undefined)[] {
  return splitTableRow(dividerLine).map((cell) => {
    const m = cell.trim().match(tableAlignRe);
    if (!m) return undefined;
    if (m[1] === ":" && m[2] === ":") return "center";
    if (m[2] === ":") return "right";
    if (m[1] === ":") return "left";
    return undefined;
  });
}

// Split the raw text into blocks, preserving byte content so a memoized
// block can be re-rendered verbatim. `index` is the positional key (block
// i always means the same source region while text only grows); `content`
// is the block's exact source lines joined by "\n".
interface Block {
  index: number;
  kind: "fence" | "heading" | "ul" | "ol" | "table" | "p";
  content: string;
  // Fence-only extras (never part of memo identity beyond content+lang).
  lang?: string;
  code?: string;
  // List items split out for the ul/ol blocks.
  items?: string[];
  // Table-only: raw header/separator/body lines.
  tableHead?: string;
  tableSep?: string;
  tableRows?: string[];
}

function splitBlocks(text: string): Block[] {
  const lines = text.split("\n");
  const blocks: Block[] = [];
  let i = 0;
  let idx = 0;
  const push = (
    kind: Block["kind"],
    contentLines: string[],
    extra?: Partial<Block>,
  ): void => {
    blocks.push({
      index: idx++,
      kind,
      content: contentLines.join("\n"),
      ...extra,
    });
  };
  while (i < lines.length) {
    const line = lines[i];
    const c = classify(line);
    if (c === null || c.kind === "blank") {
      i += 1;
      continue;
    }
    if (c.kind === "fence") {
      const body: string[] = [];
      const src: string[] = [line];
      i += 1;
      while (i < lines.length && !closingFence.test(lines[i])) {
        body.push(lines[i]);
        src.push(lines[i]);
        i += 1;
      }
      if (i < lines.length) {
        src.push(lines[i]);
        i += 1;
      } // the closing fence; an unterminated block ends at EOF
      push("fence", src, { lang: c.lang, code: body.join("\n") });
      continue;
    }
    if (c.kind === "heading") {
      push("heading", [line], { lang: String(c.level) });
      i += 1;
      continue;
    }
    if (c.kind === "bullet" || c.kind === "numbered") {
      const kind: Block["kind"] = c.kind === "bullet" ? "ul" : "ol";
      const re = c.kind === "bullet" ? bullet : numbered;
      const items: string[] = [];
      const src: string[] = [];
      while (i < lines.length) {
        const m = lines[i].match(re);
        if (!m) break;
        items.push(m[1]);
        src.push(lines[i]);
        i += 1;
      }
      push(kind, src, { items });
      continue;
    }
    // GFM pipe table: a header line containing a pipe, followed by a
    // separator row of dashes/colons. Anything less stays paragraph text.
    if (
      line.includes("|") &&
      i + 1 < lines.length &&
      lines[i + 1].includes("|") &&
      isTableDivider(lines[i + 1])
    ) {
      const head = line;
      const sep = lines[i + 1];
      const src: string[] = [line, lines[i + 1]];
      i += 2;
      while (i < lines.length) {
        const l = lines[i];
        if (l.trim() === "" || !l.includes("|")) break;
        src.push(l);
        i += 1;
      }
      push("table", src, {
        tableHead: head,
        tableSep: sep,
        tableRows: src.slice(2),
      });
      continue;
    }
    // Paragraph: consume until a blank line or a fence opener.
    const para: string[] = [];
    while (i < lines.length && !isParaContinuation(lines[i])) {
      para.push(lines[i]);
      i += 1;
    }
    push("p", para);
  }
  return blocks;
}

// Memoized per block: index + kind + content (plus fence lang/code). While
// a message streams, every block except the trailing one keeps identical
// props and skips re-rendering entirely.
const MarkdownBlock = memo(
  function MarkdownBlock({ block }: { block: Block }): ReactNode {
    const keyBase = `b${block.index}`;
    switch (block.kind) {
      case "fence":
        return (
          <div className="md-block">
            <div className="md-block-head">
              <span className="md-lang">{block.lang || "text"}</span>
              <CopyButton text={block.code ?? ""} label="copy code" />
            </div>
            <pre className="md-pre mono">
              <code>{block.code ?? ""}</code>
            </pre>
          </div>
        );
      case "heading": {
        const level = (Number(block.lang) || 1) as 1 | 2 | 3 | 4;
        const m = block.content.match(heading);
        return (
          <div className={`md-h md-h${level}`}>
            {m ? parseInline(m[2], keyBase) : block.content}
          </div>
        );
      }
      case "ul":
      case "ol": {
        const items = (block.items ?? []).map((item, j) => (
          <li key={j}>{parseInline(item, `${keyBase}l${j}`)}</li>
        ));
        return block.kind === "ul" ? (
          <ul className="md-ul">{items}</ul>
        ) : (
          <ol className="md-ol">{items}</ol>
        );
      }
      case "table": {
        const aligns = tableAlignments(block.tableSep ?? "");
        const headCells = splitTableRow(block.tableHead ?? "");
        const bodyRows = (block.tableRows ?? []).map((row) =>
          splitTableRow(row),
        );
        const cellStyle = (i: number): React.CSSProperties | undefined => {
          const a = aligns[i];
          if (a === undefined) return undefined;
          return { textAlign: a };
        };
        return (
          <div className="md-table-wrap">
            <table className="md-table">
              <thead>
                <tr>
                  {headCells.map((cell, i) => (
                    <th key={i} style={cellStyle(i)}>
                      {parseInline(cell.trim(), `${keyBase}th${i}`)}
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {bodyRows.map((row, r) => (
                  <tr key={r}>
                    {row.map((cell, i) => (
                      <td key={i} style={cellStyle(i)}>
                        {parseInline(cell.trim(), `${keyBase}td${r}_${i}`)}
                      </td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        );
      }
      default: {
        const para = block.content.split("\n");
        return (
          <p className="md-p">
            {para.map((l, j) => (
              <span key={j}>
                {parseInline(l, `${keyBase}p${j}`)}
                {j < para.length - 1 && <br />}
              </span>
            ))}
          </p>
        );
      }
    }
  },
  (prev, next) =>
    prev.block.index === next.block.index &&
    prev.block.kind === next.block.kind &&
    prev.block.content === next.block.content &&
    prev.block.lang === next.block.lang &&
    prev.block.code === next.block.code,
);

// The renderer root. `compact` tightens block margins and inline spacing
// for dense surfaces (cards, logs); the default keeps the roomy reading
// rhythm of the transcript.
function MarkdownImpl({
  text,
  compact = false,
}: {
  text: string;
  compact?: boolean;
}): ReactNode {
  const blocks = splitBlocks(text);
  if (compact) {
    return (
      <div className="md md-compact">
        {blocks.map((b) => (
          <MarkdownBlock key={`b${b.index}`} block={b} />
        ))}
      </div>
    );
  }
  return (
    <>
      {blocks.map((b) => (
        <MarkdownBlock key={`b${b.index}`} block={b} />
      ))}
    </>
  );
}

export const Markdown = memo(MarkdownImpl);
