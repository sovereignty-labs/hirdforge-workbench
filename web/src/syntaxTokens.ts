// Zero-dependency lightweight syntax tokenizer for the Worktree Review Drawer.
// Supports: JS/TS/JSX/TSX, Go, Python, CSS, HTML/XML, JSON, YAML, Markdown, Shell,
// with safe plain-text fallback for unknown extensions.

import type { InlineDiffSpan } from "./unifiedDiff";

export type SyntaxLanguage =
  | "js"
  | "go"
  | "python"
  | "css"
  | "html"
  | "json"
  | "yaml"
  | "markdown"
  | "shell"
  | "plain";

export type SyntaxTokenKind = "kw" | "fn" | "str" | "num" | "cm" | "type" | "plain";

export interface SyntaxToken {
  kind: SyntaxTokenKind;
  text: string;
}

export interface HighlightSegment {
  kind: SyntaxTokenKind;
  text: string;
  changed: boolean;
}

const JS_KEYWORDS = new Set([
  "as", "async", "await", "break", "case", "catch", "class", "const", "continue",
  "debugger", "default", "delete", "do", "else", "enum", "export", "extends",
  "false", "finally", "for", "from", "function", "get", "if", "implements",
  "import", "in", "instanceof", "interface", "let", "new", "null", "of",
  "package", "private", "protected", "public", "readonly", "return", "satisfies",
  "set", "static", "super", "switch", "this", "throw", "true", "try", "type",
  "typeof", "undefined", "var", "void", "while", "with", "yield",
]);

const JS_TYPES = new Set([
  "any", "bigint", "boolean", "never", "number", "object", "string", "symbol",
  "unknown", "Array", "Boolean", "Date", "Error", "Map", "Number", "Object",
  "Promise", "Record", "RegExp", "Set", "String", "Partial", "Pick", "Omit",
  "Readonly", "HTMLElement", "HTMLTextAreaElement", "HTMLInputElement", "AbortSignal",
]);

const GO_KEYWORDS = new Set([
  "break", "case", "chan", "const", "continue", "default", "defer", "else",
  "fallthrough", "for", "func", "go", "goto", "if", "import", "interface",
  "map", "package", "range", "return", "select", "struct", "switch", "type",
  "var", "true", "false", "nil", "iota",
]);

const GO_TYPES = new Set([
  "any", "bool", "byte", "comparable", "complex64", "complex128", "error",
  "float32", "float64", "int", "int8", "int16", "int32", "int64", "rune",
  "string", "uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
]);

const PYTHON_KEYWORDS = new Set([
  "False", "None", "True", "and", "as", "assert", "async", "await", "break",
  "class", "continue", "def", "del", "elif", "else", "except", "finally",
  "for", "from", "global", "if", "import", "in", "is", "lambda", "match",
  "nonlocal", "not", "or", "pass", "raise", "return", "try", "while", "with",
  "yield", "case",
]);

const PYTHON_TYPES = new Set([
  "bool", "bytes", "dict", "float", "frozenset", "int", "list", "object",
  "set", "str", "tuple", "type", "Any", "Callable", "Dict", "List", "Optional",
  "Sequence", "Set", "Tuple", "Union",
]);

const SHELL_KEYWORDS = new Set([
  "if", "then", "else", "elif", "fi", "for", "in", "do", "done", "while",
  "until", "case", "esac", "function", "return", "exit", "export", "local",
  "readonly", "unset", "set", "shift", "source", "exec", "eval", "trap",
  "true", "false",
]);

const CSS_AT_KEYWORDS = new Set([
  "@media", "@keyframes", "@import", "@supports", "@layer", "@container",
  "@font-face", "@charset", "@page", "@property", "@scope",
]);

export function detectLanguage(filePath: string): SyntaxLanguage {
  const normalized = filePath.replace(/\\/g, "/");
  const base = normalized.slice(normalized.lastIndexOf("/") + 1).toLowerCase();
  if (base === ".bashrc" || base === ".zshrc" || base === ".profile" || base === "makefile") {
    return "shell";
  }
  const dot = base.lastIndexOf(".");
  if (dot <= 0) return "plain";
  const ext = base.slice(dot + 1);
  switch (ext) {
    case "js":
    case "mjs":
    case "cjs":
    case "jsx":
    case "ts":
    case "mts":
    case "cts":
    case "tsx":
      return "js";
    case "go":
      return "go";
    case "py":
    case "pyw":
    case "pyi":
      return "python";
    case "css":
    case "scss":
    case "less":
      return "css";
    case "html":
    case "htm":
    case "xml":
    case "svg":
    case "xhtml":
      return "html";
    case "json":
    case "jsonc":
      return "json";
    case "yml":
    case "yaml":
      return "yaml";
    case "md":
    case "mdx":
    case "markdown":
      return "markdown";
    case "sh":
    case "bash":
    case "zsh":
    case "ksh":
      return "shell";
    default:
      return "plain";
  }
}

function pushToken(out: SyntaxToken[], kind: SyntaxTokenKind, text: string): void {
  if (text === "") return;
  const prev = out[out.length - 1];
  if (prev && prev.kind === kind) {
    prev.text += text;
  } else {
    out.push({ kind, text });
  }
}

function readQuoted(line: string, start: number, quote: string): number {
  let i = start + 1;
  while (i < line.length) {
    const ch = line[i]!;
    if (ch === "\\" && quote !== "`") {
      i += 2;
      continue;
    }
    if (ch === "\\" && quote === "`") {
      i += 2;
      continue;
    }
    if (ch === quote) {
      return i + 1;
    }
    i++;
  }
  return line.length;
}

function isIdentStart(ch: string): boolean {
  const c = ch.charCodeAt(0);
  return (c >= 65 && c <= 90) || (c >= 97 && c <= 122) || c === 95 || c === 36;
}

function isIdentPart(ch: string): boolean {
  const c = ch.charCodeAt(0);
  return (
    (c >= 65 && c <= 90) ||
    (c >= 97 && c <= 122) ||
    (c >= 48 && c <= 57) ||
    c === 95 ||
    c === 36
  );
}

function isDigit(ch: string): boolean {
  const c = ch.charCodeAt(0);
  return c >= 48 && c <= 57;
}

function isUpperAscii(ch: string): boolean {
  const c = ch.charCodeAt(0);
  return c >= 65 && c <= 90;
}

function tokenizeCodeLike(
  line: string,
  keywords: Set<string>,
  types: Set<string>,
  opts: {
    lineComment: "//" | "#";
    blockComment?: boolean;
    backtickString?: boolean;
    decoratorAt?: boolean;
  },
): SyntaxToken[] {
  const out: SyntaxToken[] = [];
  const len = line.length;
  let i = 0;

  while (i < len) {
    const ch = line[i]!;
    const next = i + 1 < len ? line[i + 1]! : "";

    // Line comment
    if (
      (opts.lineComment === "//" && ch === "/" && next === "/") ||
      (opts.lineComment === "#" && ch === "#")
    ) {
      pushToken(out, "cm", line.slice(i));
      break;
    }

    // Block comment /* ... */
    if (opts.blockComment && ch === "/" && next === "*") {
      const end = line.indexOf("*/", i + 2);
      const stop = end === -1 ? len : end + 2;
      pushToken(out, "cm", line.slice(i, stop));
      i = stop;
      continue;
    }

    // Strings
    if (ch === '"' || ch === "'" || (opts.backtickString && ch === "`")) {
      // Python triple quotes on a single line
      if (
        opts.lineComment === "#" &&
        line.slice(i, i + 3) === ch + ch + ch
      ) {
        const end = line.indexOf(ch + ch + ch, i + 3);
        const stop = end === -1 ? len : end + 3;
        pushToken(out, "str", line.slice(i, stop));
        i = stop;
        continue;
      }
      const stop = readQuoted(line, i, ch);
      pushToken(out, "str", line.slice(i, stop));
      i = stop;
      continue;
    }

    // Python / TS decorators
    if (opts.decoratorAt && ch === "@" && i + 1 < len && isIdentStart(line[i + 1]!)) {
      let j = i + 2;
      while (j < len && (isIdentPart(line[j]!) || line[j] === ".")) j++;
      pushToken(out, "fn", line.slice(i, j));
      i = j;
      continue;
    }

    // Numbers (decimal, hex, binary, octal, underscores, floats)
    if (isDigit(ch) || (ch === "." && next !== "" && isDigit(next))) {
      let j = i + 1;
      while (j < len && /[0-9a-fA-FxXoObBeE._+-]/.test(line[j]!)) {
        if ((line[j] === "+" || line[j] === "-") && line[j - 1] !== "e" && line[j - 1] !== "E") {
          break;
        }
        j++;
      }
      pushToken(out, "num", line.slice(i, j));
      i = j;
      continue;
    }

    // Identifiers, keywords, types, function calls
    if (isIdentStart(ch)) {
      let j = i + 1;
      while (j < len && isIdentPart(line[j]!)) j++;
      const word = line.slice(i, j);

      // Peek past spaces to see if this is a call `foo(`
      let peek = j;
      while (peek < len && line[peek] === " ") peek++;
      const followedByParen = peek < len && line[peek] === "(";

      if (keywords.has(word)) {
        pushToken(out, "kw", word);
      } else if (types.has(word)) {
        pushToken(out, "type", word);
      } else if (followedByParen) {
        pushToken(out, "fn", word);
      } else if (word.length > 1 && isUpperAscii(word[0]!) && /[a-z]/.test(word)) {
        pushToken(out, "type", word);
      } else {
        pushToken(out, "plain", word);
      }
      i = j;
      continue;
    }

    pushToken(out, "plain", ch);
    i++;
  }
  return out;
}

function tokenizeJson(line: string): SyntaxToken[] {
  const out: SyntaxToken[] = [];
  const len = line.length;
  let i = 0;
  while (i < len) {
    const ch = line[i]!;
    if (ch === "/" && line[i + 1] === "/") {
      pushToken(out, "cm", line.slice(i));
      break;
    }
    if (ch === '"') {
      const stop = readQuoted(line, i, '"');
      const token = line.slice(i, stop);
      let peek = stop;
      while (peek < len && (line[peek] === " " || line[peek] === "\t")) peek++;
      pushToken(out, line[peek] === ":" ? "kw" : "str", token);
      i = stop;
      continue;
    }
    if ((ch === "-" && i + 1 < len && isDigit(line[i + 1]!)) || isDigit(ch)) {
      let j = i + 1;
      while (j < len && /[0-9eE.+-]/.test(line[j]!)) j++;
      pushToken(out, "num", line.slice(i, j));
      i = j;
      continue;
    }
    if (isIdentStart(ch)) {
      let j = i + 1;
      while (j < len && isIdentPart(line[j]!)) j++;
      const word = line.slice(i, j);
      pushToken(
        out,
        word === "true" || word === "false" || word === "null" ? "kw" : "plain",
        word,
      );
      i = j;
      continue;
    }
    pushToken(out, "plain", ch);
    i++;
  }
  return out;
}

function tokenizeYaml(line: string): SyntaxToken[] {
  const out: SyntaxToken[] = [];
  const trimmed = line.trimStart();
  if (trimmed.startsWith("#")) {
    return [{ kind: "cm", text: line }];
  }
  if (trimmed === "---" || trimmed === "...") {
    return [{ kind: "kw", text: line }];
  }

  // Key: value detection
  const keyMatch = line.match(/^(\s*(?:-\s+)?)([A-Za-z0-9_.-]+)(\s*:)(.*)$/);
  if (keyMatch) {
    if (keyMatch[1]) pushToken(out, "plain", keyMatch[1]);
    pushToken(out, "kw", keyMatch[2]!);
    pushToken(out, "plain", keyMatch[3]!);
    const rest = keyMatch[4] ?? "";
    tokenizeYamlValue(rest, out);
    return out;
  }

  tokenizeYamlValue(line, out);
  return out;
}

function tokenizeYamlValue(rest: string, out: SyntaxToken[]): void {
  const len = rest.length;
  let i = 0;
  while (i < len) {
    const ch = rest[i]!;
    if (ch === "#" && (i === 0 || rest[i - 1] === " " || rest[i - 1] === "\t")) {
      pushToken(out, "cm", rest.slice(i));
      return;
    }
    if (ch === '"' || ch === "'") {
      const stop = readQuoted(rest, i, ch);
      pushToken(out, "str", rest.slice(i, stop));
      i = stop;
      continue;
    }
    if ((ch === "-" && i + 1 < len && isDigit(rest[i + 1]!)) || isDigit(ch)) {
      if (i === 0 || /[\s,[\]]/.test(rest[i - 1]!)) {
        let j = i + 1;
        while (j < len && /[0-9eE._+-]/.test(rest[j]!)) j++;
        if (j === len || /[\s,[\]#]/.test(rest[j]!)) {
          pushToken(out, "num", rest.slice(i, j));
          i = j;
          continue;
        }
      }
    }
    if (isIdentStart(ch)) {
      let j = i + 1;
      while (j < len && isIdentPart(rest[j]!)) j++;
      const word = rest.slice(i, j);
      const lower = word.toLowerCase();
      if (
        (lower === "true" || lower === "false" || lower === "null" || lower === "yes" || lower === "no") &&
        (i === 0 || /[\s,[\]]/.test(rest[i - 1]!)) &&
        (j === len || /[\s,[\]#]/.test(rest[j]!))
      ) {
        pushToken(out, "kw", word);
      } else {
        pushToken(out, "plain", word);
      }
      i = j;
      continue;
    }
    pushToken(out, "plain", ch);
    i++;
  }
}

function tokenizeCss(line: string): SyntaxToken[] {
  const out: SyntaxToken[] = [];
  const len = line.length;
  let i = 0;
  while (i < len) {
    const ch = line[i]!;
    if (ch === "/" && line[i + 1] === "*") {
      const end = line.indexOf("*/", i + 2);
      const stop = end === -1 ? len : end + 2;
      pushToken(out, "cm", line.slice(i, stop));
      i = stop;
      continue;
    }
    if (ch === '"' || ch === "'") {
      const stop = readQuoted(line, i, ch);
      pushToken(out, "str", line.slice(i, stop));
      i = stop;
      continue;
    }
    if (ch === "@") {
      let j = i + 1;
      while (j < len && /[a-zA-Z-]/.test(line[j]!)) j++;
      const word = line.slice(i, j);
      pushToken(out, CSS_AT_KEYWORDS.has(word) ? "kw" : "fn", word);
      i = j;
      continue;
    }
    // Hex color
    if (ch === "#" && i + 1 < len && /[0-9a-fA-F]/.test(line[i + 1]!)) {
      let j = i + 1;
      while (j < len && /[0-9a-fA-F]/.test(line[j]!)) j++;
      pushToken(out, "num", line.slice(i, j));
      i = j;
      continue;
    }
    // CSS custom property --var-name
    if (ch === "-" && line[i + 1] === "-") {
      let j = i + 2;
      while (j < len && /[a-zA-Z0-9_-]/.test(line[j]!)) j++;
      pushToken(out, "type", line.slice(i, j));
      i = j;
      continue;
    }
    // Number with optional CSS unit
    if (isDigit(ch) || (ch === "." && i + 1 < len && isDigit(line[i + 1]!))) {
      let j = i + 1;
      while (j < len && /[0-9.a-zA-Z%]/.test(line[j]!)) j++;
      pushToken(out, "num", line.slice(i, j));
      i = j;
      continue;
    }
    if (isIdentStart(ch) || (ch === "-" && i + 1 < len && /[a-zA-Z]/.test(line[i + 1]!))) {
      let j = i + 1;
      while (j < len && /[a-zA-Z0-9_-]/.test(line[j]!)) j++;
      const word = line.slice(i, j);
      let peek = j;
      while (peek < len && line[peek] === " ") peek++;
      if (line[peek] === "(") {
        pushToken(out, "fn", word);
      } else if (line[peek] === ":") {
        pushToken(out, "kw", word);
      } else {
        pushToken(out, "plain", word);
      }
      i = j;
      continue;
    }
    pushToken(out, "plain", ch);
    i++;
  }
  return out;
}

function tokenizeHtml(line: string): SyntaxToken[] {
  const out: SyntaxToken[] = [];
  const len = line.length;
  let i = 0;
  while (i < len) {
    const ch = line[i]!;
    if (line.startsWith("<!--", i)) {
      const end = line.indexOf("-->", i + 4);
      const stop = end === -1 ? len : end + 3;
      pushToken(out, "cm", line.slice(i, stop));
      i = stop;
      continue;
    }
    if (ch === "<") {
      const close = line.indexOf(">", i + 1);
      const tagEnd = close === -1 ? len : close + 1;
      tokenizeHtmlTag(line.slice(i, tagEnd), out);
      i = tagEnd;
      continue;
    }
    const nextTag = line.indexOf("<", i);
    const stop = nextTag === -1 ? len : nextTag;
    pushToken(out, "plain", line.slice(i, stop));
    i = stop;
  }
  return out;
}

function tokenizeHtmlTag(tag: string, out: SyntaxToken[]): void {
  const len = tag.length;
  let i = 0;
  // Opening `<`, `</`, or `<!`
  if (tag.startsWith("</") || tag.startsWith("<!")) {
    pushToken(out, "plain", tag.slice(0, 2));
    i = 2;
  } else {
    pushToken(out, "plain", tag.slice(0, 1));
    i = 1;
  }
  // Tag name
  let j = i;
  while (j < len && /[A-Za-z0-9:_-]/.test(tag[j]!)) j++;
  if (j > i) {
    pushToken(out, "kw", tag.slice(i, j));
    i = j;
  }
  while (i < len) {
    const ch = tag[i]!;
    if (ch === '"' || ch === "'") {
      const stop = readQuoted(tag, i, ch);
      pushToken(out, "str", tag.slice(i, stop));
      i = stop;
      continue;
    }
    if (/[A-Za-z_:@]/.test(ch)) {
      let k = i + 1;
      while (k < len && /[A-Za-z0-9_:.-]/.test(tag[k]!)) k++;
      pushToken(out, "type", tag.slice(i, k));
      i = k;
      continue;
    }
    pushToken(out, "plain", ch);
    i++;
  }
}

function tokenizeMarkdown(line: string): SyntaxToken[] {
  const trimmed = line.trimStart();
  if (/^#{1,6}\s/.test(trimmed)) {
    return [{ kind: "kw", text: line }];
  }
  if (/^```/.test(trimmed)) {
    return [{ kind: "cm", text: line }];
  }
  if (/^>\s?/.test(trimmed)) {
    return [{ kind: "cm", text: line }];
  }
  const out: SyntaxToken[] = [];
  const len = line.length;
  let i = 0;
  while (i < len) {
    const ch = line[i]!;
    if (ch === "`") {
      const end = line.indexOf("`", i + 1);
      if (end > i) {
        pushToken(out, "str", line.slice(i, end + 1));
        i = end + 1;
        continue;
      }
    }
    if (ch === "[" && line.indexOf("](", i + 1) > i) {
      const mid = line.indexOf("](", i + 1);
      const end = line.indexOf(")", mid + 2);
      if (end > mid) {
        pushToken(out, "fn", line.slice(i, mid + 1));
        pushToken(out, "str", line.slice(mid + 1, end + 1));
        i = end + 1;
        continue;
      }
    }
    if (line.startsWith("**", i)) {
      const end = line.indexOf("**", i + 2);
      if (end > i) {
        pushToken(out, "kw", line.slice(i, end + 2));
        i = end + 2;
        continue;
      }
    }
    pushToken(out, "plain", ch);
    i++;
  }
  return out;
}

function tokenizeShell(line: string): SyntaxToken[] {
  const out: SyntaxToken[] = [];
  const len = line.length;
  let i = 0;
  while (i < len) {
    const ch = line[i]!;
    if (ch === "#" && (i === 0 || /\s/.test(line[i - 1]!))) {
      pushToken(out, "cm", line.slice(i));
      break;
    }
    if (ch === '"' || ch === "'") {
      const stop = readQuoted(line, i, ch);
      pushToken(out, "str", line.slice(i, stop));
      i = stop;
      continue;
    }
    // Variable expansion $VAR or ${VAR}
    if (ch === "$") {
      if (line[i + 1] === "{") {
        const end = line.indexOf("}", i + 2);
        const stop = end === -1 ? len : end + 1;
        pushToken(out, "type", line.slice(i, stop));
        i = stop;
        continue;
      }
      if (i + 1 < len && /[A-Za-z0-9_?@#*$!-]/.test(line[i + 1]!)) {
        let j = i + 2;
        while (j < len && /[A-Za-z0-9_]/.test(line[j]!)) j++;
        pushToken(out, "type", line.slice(i, j));
        i = j;
        continue;
      }
    }
    if (isDigit(ch) && (i === 0 || /[\s=:(]/.test(line[i - 1]!))) {
      let j = i + 1;
      while (j < len && isDigit(line[j]!)) j++;
      if (j === len || /[\s;)|&>]/.test(line[j]!)) {
        pushToken(out, "num", line.slice(i, j));
        i = j;
        continue;
      }
    }
    if (isIdentStart(ch) && ch !== "$") {
      let j = i + 1;
      while (j < len && /[A-Za-z0-9_-]/.test(line[j]!)) j++;
      const word = line.slice(i, j);
      if (SHELL_KEYWORDS.has(word)) {
        pushToken(out, "kw", word);
      } else if (j < len && line[j] === "=") {
        pushToken(out, "type", word);
      } else {
        pushToken(out, "plain", word);
      }
      i = j;
      continue;
    }
    pushToken(out, "plain", ch);
    i++;
  }
  return out;
}

export function tokenizeLine(line: string, lang: SyntaxLanguage): SyntaxToken[] {
  if (line === "") return [];
  // Guard pathological minified single-line files so rendering stays instant.
  if (line.length > 2000 || lang === "plain") {
    return [{ kind: "plain", text: line }];
  }
  switch (lang) {
    case "js":
      return tokenizeCodeLike(line, JS_KEYWORDS, JS_TYPES, {
        lineComment: "//",
        blockComment: true,
        backtickString: true,
        decoratorAt: true,
      });
    case "go":
      return tokenizeCodeLike(line, GO_KEYWORDS, GO_TYPES, {
        lineComment: "//",
        blockComment: true,
        backtickString: true,
      });
    case "python":
      return tokenizeCodeLike(line, PYTHON_KEYWORDS, PYTHON_TYPES, {
        lineComment: "#",
        decoratorAt: true,
      });
    case "css":
      return tokenizeCss(line);
    case "html":
      return tokenizeHtml(line);
    case "json":
      return tokenizeJson(line);
    case "yaml":
      return tokenizeYaml(line);
    case "markdown":
      return tokenizeMarkdown(line);
    case "shell":
      return tokenizeShell(line);
    default:
      return [{ kind: "plain", text: line }];
  }
}

/**
 * Intersects syntax tokens with inline word-diff spans so changed tokens keep
 * their syntax color AND receive inline diff emphasis.
 */
export function mergeTokensWithInlineSpans(
  tokens: SyntaxToken[],
  spans?: InlineDiffSpan[],
): HighlightSegment[] {
  if (!spans || spans.length === 0) {
    return tokens.map((t) => ({ kind: t.kind, text: t.text, changed: false }));
  }
  if (tokens.length === 0) {
    return spans.map((s) => ({ kind: "plain", text: s.text, changed: s.changed }));
  }

  const out: HighlightSegment[] = [];
  let ti = 0;
  let tOff = 0;
  let si = 0;
  let sOff = 0;

  while (ti < tokens.length && si < spans.length) {
    const tok = tokens[ti]!;
    const sp = spans[si]!;
    const tRem = tok.text.length - tOff;
    const sRem = sp.text.length - sOff;
    const take = Math.min(tRem, sRem);
    if (take > 0) {
      out.push({
        kind: tok.kind,
        text: tok.text.slice(tOff, tOff + take),
        changed: sp.changed,
      });
    }
    tOff += take;
    sOff += take;
    if (tOff >= tok.text.length) {
      ti++;
      tOff = 0;
    }
    if (sOff >= sp.text.length) {
      si++;
      sOff = 0;
    }
  }
  return out;
}
