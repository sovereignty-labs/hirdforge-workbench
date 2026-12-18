import { describe, expect, it } from "vitest";
import {
  detectLanguage,
  mergeTokensWithInlineSpans,
  tokenizeLine,
  type SyntaxLanguage,
} from "./syntaxTokens";

function joinTokens(line: string, lang: SyntaxLanguage): string {
  return tokenizeLine(line, lang)
    .map((t) => t.text)
    .join("");
}

describe("syntaxTokens — zero-dependency multi-language tokenizer", () => {
  it("detects all 10 language families and falls back safely to plain text", () => {
    expect(detectLanguage("src/App.tsx")).toBe("js");
    expect(detectLanguage("src/math.js")).toBe("js");
    expect(detectLanguage("cmd/server/main.go")).toBe("go");
    expect(detectLanguage("scripts/train.py")).toBe("python");
    expect(detectLanguage("web/src/theme.css")).toBe("css");
    expect(detectLanguage("public/index.html")).toBe("html");
    expect(detectLanguage("assets/logo.svg")).toBe("html");
    expect(detectLanguage("package.json")).toBe("json");
    expect(detectLanguage(".github/workflows/ci.yml")).toBe("yaml");
    expect(detectLanguage("README.md")).toBe("markdown");
    expect(detectLanguage("scripts/release.sh")).toBe("shell");
    expect(detectLanguage("scripts/deploy.bash")).toBe("shell");
    expect(detectLanguage("notes.unknownext")).toBe("plain");
    expect(detectLanguage("LICENSE")).toBe("plain");
  });

  it("tokenizes JS/TS/JSX/TSX keywords, types, functions, strings, numbers, comments", () => {
    const line = `export const count: number = computeTotal("ok", 42); // done`;
    const tokens = tokenizeLine(line, "js");
    expect(joinTokens(line, "js")).toBe(line);
    expect(tokens).toContainEqual({ kind: "kw", text: "export" });
    expect(tokens).toContainEqual({ kind: "kw", text: "const" });
    expect(tokens).toContainEqual({ kind: "type", text: "number" });
    expect(tokens).toContainEqual({ kind: "fn", text: "computeTotal" });
    expect(tokens).toContainEqual({ kind: "str", text: '"ok"' });
    expect(tokens).toContainEqual({ kind: "num", text: "42" });
    expect(tokens).toContainEqual({ kind: "cm", text: "// done" });
  });

  it("tokenizes Go cleanly", () => {
    const line = `func (s *Server) handleDiff(n int) error { return fmt.Errorf("bad %d", 500) }`;
    const tokens = tokenizeLine(line, "go");
    expect(joinTokens(line, "go")).toBe(line);
    expect(tokens).toContainEqual({ kind: "kw", text: "func" });
    expect(tokens).toContainEqual({ kind: "type", text: "Server" });
    expect(tokens).toContainEqual({ kind: "fn", text: "handleDiff" });
    expect(tokens).toContainEqual({ kind: "type", text: "int" });
    expect(tokens).toContainEqual({ kind: "type", text: "error" });
    expect(tokens).toContainEqual({ kind: "str", text: '"bad %d"' });
    expect(tokens).toContainEqual({ kind: "num", text: "500" });
  });

  it("tokenizes Python cleanly", () => {
    const line = `def parse_score(val: float) -> Optional[int]: return int(val) # cast`;
    const tokens = tokenizeLine(line, "python");
    expect(joinTokens(line, "python")).toBe(line);
    expect(tokens).toContainEqual({ kind: "kw", text: "def" });
    expect(tokens).toContainEqual({ kind: "fn", text: "parse_score" });
    expect(tokens).toContainEqual({ kind: "type", text: "float" });
    expect(tokens).toContainEqual({ kind: "type", text: "Optional" });
    expect(tokens).toContainEqual({ kind: "cm", text: "# cast" });
  });

  it("tokenizes CSS cleanly", () => {
    const line = `  background: var(--surface); border-radius: 8px; /* pill */`;
    const tokens = tokenizeLine(line, "css");
    expect(joinTokens(line, "css")).toBe(line);
    expect(tokens).toContainEqual({ kind: "kw", text: "background" });
    expect(tokens).toContainEqual({ kind: "fn", text: "var" });
    expect(tokens).toContainEqual({ kind: "type", text: "--surface" });
    expect(tokens).toContainEqual({ kind: "num", text: "8px" });
    expect(tokens).toContainEqual({ kind: "cm", text: "/* pill */" });
  });

  it("tokenizes HTML/XML cleanly", () => {
    const line = `<button class="btn" data-id="1">Save</button><!-- ok -->`;
    const tokens = tokenizeLine(line, "html");
    expect(joinTokens(line, "html")).toBe(line);
    expect(tokens).toContainEqual({ kind: "kw", text: "button" });
    expect(tokens).toContainEqual({ kind: "type", text: "class" });
    expect(tokens).toContainEqual({ kind: "str", text: '"btn"' });
    expect(tokens).toContainEqual({ kind: "cm", text: "<!-- ok -->" });
  });

  it("tokenizes JSON cleanly", () => {
    const line = `  "ahead": 2, "clean": false, "name": "workbench"`;
    const tokens = tokenizeLine(line, "json");
    expect(joinTokens(line, "json")).toBe(line);
    expect(tokens).toContainEqual({ kind: "kw", text: '"ahead"' });
    expect(tokens).toContainEqual({ kind: "num", text: "2" });
    expect(tokens).toContainEqual({ kind: "kw", text: "false" });
    expect(tokens).toContainEqual({ kind: "str", text: '"workbench"' });
  });

  it("tokenizes YAML cleanly", () => {
    const line = `  timeout_seconds: 120 # max`;
    const tokens = tokenizeLine(line, "yaml");
    expect(joinTokens(line, "yaml")).toBe(line);
    expect(tokens).toContainEqual({ kind: "kw", text: "timeout_seconds" });
    expect(tokens).toContainEqual({ kind: "num", text: "120" });
    expect(tokens).toContainEqual({ kind: "cm", text: "# max" });
  });

  it("tokenizes Markdown cleanly", () => {
    const h = "## Review Checklist";
    expect(tokenizeLine(h, "markdown")).toEqual([{ kind: "kw", text: h }]);

    const inline = "Run `npm test` and read [docs](https://example.com) now";
    const tokens = tokenizeLine(inline, "markdown");
    expect(joinTokens(inline, "markdown")).toBe(inline);
    expect(tokens).toContainEqual({ kind: "str", text: "`npm test`" });
    expect(tokens).toContainEqual({ kind: "fn", text: "[docs]" });
  });

  it("tokenizes Shell cleanly", () => {
    const line = `if [ "$COUNT" -gt 3 ]; then echo "done"; fi # check`;
    const tokens = tokenizeLine(line, "shell");
    expect(joinTokens(line, "shell")).toBe(line);
    expect(tokens).toContainEqual({ kind: "kw", text: "if" });
    expect(tokens).toContainEqual({ kind: "str", text: '"$COUNT"' });
    expect(tokens).toContainEqual({ kind: "num", text: "3" });
    expect(tokens).toContainEqual({ kind: "kw", text: "then" });
    expect(tokens).toContainEqual({ kind: "cm", text: "# check" });
  });

  it("falls back safely to plain text for unknown extensions and huge minified lines", () => {
    expect(tokenizeLine("plain content 123", "plain")).toEqual([
      { kind: "plain", text: "plain content 123" },
    ]);
    const huge = "x".repeat(2500);
    expect(tokenizeLine(huge, "js")).toEqual([{ kind: "plain", text: huge }]);
  });

  it("composes syntax tokens with inline word-diff spans losslessly", () => {
    const line = `const x = "oldValue";`;
    const tokens = tokenizeLine(line, "js");
    const spans = [
      { text: `const x = "`, changed: false },
      { text: "oldValue", changed: true },
      { text: `";`, changed: false },
    ];
    const merged = mergeTokensWithInlineSpans(tokens, spans);
    expect(merged.map((s) => s.text).join("")).toBe(line);
    const changedSeg = merged.find((s) => s.changed);
    expect(changedSeg).toEqual({ kind: "str", text: "oldValue", changed: true });
  });
});
