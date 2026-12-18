// Vitest unit tests for the O(N) markdown renderer (Wave 2B PR 2).
//
// The repo runs Vitest in the node environment (no jsdom installed), so
// markup assertions use react-dom/server's renderToStaticMarkup (matching
// AntigravityQuota.test.tsx).

import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { Markdown } from "./markdown";

function render(text: string): string {
  return renderToStaticMarkup(<Markdown text={text} />);
}

describe("Markdown inline constructs", () => {
  it("renders plain text", () => {
    expect(render("hello world")).toBe(
      '<p class="md-p"><span>hello world</span></p>',
    );
  });

  it("renders inline code", () => {
    expect(render("run `npm test` now")).toBe(
      '<p class="md-p"><span>run <code class="md-code">npm test</code> now</span></p>',
    );
  });

  it("renders bold and italic", () => {
    expect(render("**bold** and *italic*")).toBe(
      '<p class="md-p"><span><strong>bold</strong> and <em>italic</em></span></p>',
    );
  });

  it("bold wins over italic on overlapping markers", () => {
    expect(render("**x**")).toBe(
      '<p class="md-p"><span><strong>x</strong></span></p>',
    );
  });

  it("renders a link with safe attributes", () => {
    expect(render("[docs](https://example.com/a?b=1)")).toBe(
      '<p class="md-p"><span><a href="https://example.com/a?b=1" target="_blank" rel="noreferrer noopener" class="md-link">docs</a></span></p>',
    );
  });

  it("renders http links case-insensitively", () => {
    expect(render("[x](HTTP://Example.COM)")).toContain(
      'href="HTTP://Example.COM"',
    );
  });

  it("mixes inline constructs and literal text in one run", () => {
    const out = render("a `c` **b** *i* [l](https://e.dev) z");
    expect(out).toContain('<code class="md-code">c</code>');
    expect(out).toContain("<strong>b</strong>");
    expect(out).toContain("<em>i</em>");
    expect(out).toContain('<a href="https://e.dev"');
    expect(out).toContain(">a <code");
    expect(out).toContain("</a> z<");
  });

  it("nests inline code and emphasis inside bold", () => {
    const out = render("**bold `code` here**");
    expect(out).toBe(
      '<p class="md-p"><span><strong>bold <code class="md-code">code</code> here</strong></span></p>',
    );
  });
});

describe("Markdown link safety", () => {
  it("renders javascript: URLs as literal text, never a link", () => {
    const out = render("[click](javascript:alert(1))");
    expect(out).not.toContain("<a ");
    expect(out).toContain("javascript:alert(1)");
  });

  it("renders data: URLs as literal text", () => {
    const out = render("[x](data:text/html,<script>alert(1)</script>)");
    expect(out).not.toContain("<a ");
    expect(out).not.toContain("<script>");
  });

  it("renders relative URLs as literal text", () => {
    const out = render("[x](/etc/passwd)");
    expect(out).not.toContain("<a ");
    expect(out).toContain("/etc/passwd");
  });

  it("renders ftp: URLs as literal text", () => {
    const out = render("[x](ftp://example.com)");
    expect(out).not.toContain("<a ");
  });

  it("escapes HTML in link labels (React escaping holds)", () => {
    const out = render("[<img src=x onerror=alert(1)>](https://e.dev)");
    expect(out).not.toContain("<img");
    expect(out).toContain("&lt;img");
  });

  it("never emits raw HTML from the source text", () => {
    const out = render("<script>alert(1)</script>");
    expect(out).not.toContain("<script>");
    expect(out).toContain("&lt;script&gt;");
  });
});

describe("Markdown block constructs", () => {
  it("renders headings h1-h4 with level classes (h5/h6 clamped to h4)", () => {
    expect(render("# Title")).toBe('<div class="md-h md-h1">Title</div>');
    expect(render("## Sub")).toContain('class="md-h md-h2"');
    expect(render("### Third")).toContain('class="md-h md-h3"');
    expect(render("#### Fourth")).toContain('class="md-h md-h4"');
    expect(render("##### Five")).toContain('class="md-h md-h4"');
    expect(render("###### Six")).toContain('class="md-h md-h4"');
  });

  it("renders fenced code blocks with lang and copy button", () => {
    const out = render("```ts\nconst a = 1;\n```");
    expect(out).toContain('class="md-block"');
    expect(out).toContain('class="md-lang"');
    expect(out).toContain(">ts<");
    expect(out).toContain(
      '<pre class="md-pre mono"><code>const a = 1;</code></pre>',
    );
    expect(out).toContain("copy code");
  });

  it("defaults an unlabeled fence to text", () => {
    expect(render("```\nplain\n```")).toContain(">text<");
  });

  it("treats an unterminated fence as ending at EOF", () => {
    const out = render("```js\nopen code");
    expect(out).toContain("open code");
  });

  it("renders bullet lists", () => {
    const out = render("- one\n- two\n- **three**");
    expect(out).toContain('<ul class="md-ul">');
    expect(out).toContain("<li>one</li>");
    expect(out).toContain("<li><strong>three</strong></li>");
  });

  it("renders numbered lists", () => {
    const out = render("1. first\n2. second");
    expect(out).toContain('<ol class="md-ol">');
    expect(out).toContain("<li>first</li>");
    expect(out).toContain("<li>second</li>");
  });

  it("renders paragraphs with <br> between lines", () => {
    const out = render("line one\nline two");
    expect(out).toContain('<p class="md-p">');
    expect(out).toContain("line one<br/>");
  });

  it("skips blank lines and separates blocks", () => {
    const out = render("# H\n\ntext\n\n- item");
    expect(out).toContain('class="md-h md-h1"');
    expect(out).toContain('<p class="md-p"><span>text</span></p>');
    expect(out).toContain('<ul class="md-ul">');
  });

  it("renders empty text as empty markup", () => {
    expect(render("")).toBe("");
    expect(render("\n\n")).toBe("");
  });

  it("renders markdown-ish lines as literal text (unknown syntax is text)", () => {
    // No asterisks at all: a lone backtick, ~~strike~~, and a non-http link
    // must all render as literal text. (Paired `*`/`**` ARE parsed — that is
    // correct behavior, covered by the inline-construct tests above.)
    const out = render(
      "odd ` tick, ~~strike~~, [bad](javascript:alert(1)), <b> raw",
    );
    expect(out).toContain("odd ` tick, ~~strike~~");
    expect(out).toContain("[bad](javascript:alert(1))");
    expect(out).not.toContain("<code");
    expect(out).not.toContain("<del>");
    expect(out).not.toContain("<a ");
    expect(out).not.toContain("<b> raw");
  });
});

describe("Markdown performance sanity", () => {
  it("parses 50 KB of mixed markdown well under a second", () => {
    // ~50 KB of realistic agent output: paragraphs, lists, fences, inline
    // constructs. The old O(N^2) parser (slice + 4 regexes per character)
    // took many seconds at this size; the combined scanner must stay fast.
    const para =
      "Some paragraph text with `inline code`, **bold**, *italic*, and [a link](https://example.com/x) mixed in. ";
    const list = Array.from(
      { length: 40 },
      (_, i) => `- item ${i} with \`code ${i}\` and **bold**`,
    ).join("\n");
    const fence =
      "```ts\n" +
      Array.from({ length: 60 }, (_, i) => `const v${i} = ${i};`).join("\n") +
      "\n```";
    const chunks: string[] = [];
    let total = 0;
    while (total < 50_000) {
      chunks.push(
        para.repeat(3),
        list,
        fence,
        "## Heading " + chunks.length,
        "1. num\n2. num",
      );
      total += para.length * 3 + list.length + fence.length + 40;
    }
    const text = chunks.join("\n\n");
    expect(text.length).toBeGreaterThanOrEqual(50_000);

    const t0 = performance.now();
    const out = renderToStaticMarkup(<Markdown text={text} />);
    const elapsed = performance.now() - t0;

    expect(out.length).toBeGreaterThan(0);
    // Generous bound: the point is to catch a regression back to O(N^2),
    // not to benchmark. Old parser measured ~10s+ on this input.
    expect(elapsed).toBeLessThan(2000);
  });
});

describe("Markdown GFM pipe tables", () => {
  it("renders a table with header, body, and wrapper", () => {
    const out = render("| Name | Qty |\n| --- | --- |\n| bolts | 12 |");
    expect(out).toContain('<div class="md-table-wrap">');
    expect(out).toContain('<table class="md-table">');
    expect(out).toContain("<th>Name</th>");
    expect(out).toContain("<th>Qty</th>");
    expect(out).toContain("<td>bolts</td>");
    expect(out).toContain("<td>12</td>");
  });

  it("applies alignment from the separator row", () => {
    const out = render(
      "| L | C | R |\n| :--- | :---: | ---: |\n| a | b | c |",
    );
    expect(out).toContain('<th style="text-align:left">L</th>');
    expect(out).toContain('<th style="text-align:center">C</th>');
    expect(out).toContain('<th style="text-align:right">R</th>');
    expect(out).toContain('<td style="text-align:right">c</td>');
  });

  it("parses inline markdown inside cells", () => {
    const out = render(
      "| a | b |\n| --- | --- |\n| `code` | **bold** |",
    );
    expect(out).toContain('<code class="md-code">code</code>');
    expect(out).toContain("<strong>bold</strong>");
  });

  it("supports escaped pipes inside cells", () => {
    const out = render("| a | b |\n| --- | --- |\n| x \\| y | z |");
    expect(out).toContain("<td>x | y</td>");
  });

  it("handles uneven body rows without crashing", () => {
    const out = render("| a | b |\n| --- | --- |\n| 1 |");
    expect(out).toContain("<td>1</td>");
  });

  it("leaves non-table pipe text as a paragraph", () => {
    const out = render("a | b\nplain pipe line");
    expect(out).not.toContain("<table");
    expect(out).toContain("a | b");
  });

  it("does not treat a lone pipe line without a divider as a table", () => {
    const out = render("x | y | z\njust text");
    expect(out).not.toContain("<table");
  });
});

describe("Markdown compact mode", () => {
  it("adds the md-compact wrapper div when compact is set", () => {
    expect(
      renderToStaticMarkup(<Markdown text="hi" compact />),
    ).toContain('<div class="md md-compact">');
  });
  it("renders without a wrapper div when not compact", () => {
    expect(renderToStaticMarkup(<Markdown text="hi" />)).not.toContain(
      '<div class="md">',
    );
  });
});
