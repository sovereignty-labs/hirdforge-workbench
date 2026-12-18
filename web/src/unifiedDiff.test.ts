import { describe, expect, it } from "vitest";
import {
  buildSplitRows,
  computeGapBeforeHunk,
  computeInlineDiff,
  parseLegacyDiffPayload,
  parseStructuredDiffFiles,
  parseUnifiedDiff,
} from "./unifiedDiff";

const SAMPLE_MULTI_DIFF = [
  "diff --git a/src/math.js b/src/math.js",
  "index 1111111..2222222 100644",
  "--- a/src/math.js",
  "+++ b/src/math.js",
  "@@ -1,4 +1,5 @@ export function add(a, b)",
  " export function add(a, b) {",
  "-  return a + b;",
  "+  return a + b + 1;",
  " }",
  "+export const VERSION = 2;",
  "diff --git a/src/oldName.ts b/src/newName.ts",
  "similarity index 90%",
  "rename from src/oldName.ts",
  "rename to src/newName.ts",
  "--- a/src/oldName.ts",
  "+++ b/src/newName.ts",
  "@@ -1,2 +1,2 @@",
  "-export const label = 'old';",
  "+export const label = 'new';",
  " export const stable = true;",
  "diff --git a/assets/icon.png b/assets/icon.png",
  "new file mode 100644",
  "Binary files /dev/null and b/assets/icon.png differ",
].join("\n");

describe("unifiedDiff parser", () => {
  it("parses multi-file diffs with exact counts, statuses, renames, and binary detection", () => {
    const files = parseUnifiedDiff(SAMPLE_MULTI_DIFF);
    expect(files).toHaveLength(3);

    const math = files[0]!;
    expect(math.path).toBe("src/math.js");
    expect(math.status).toBe("M");
    expect(math.additions).toBe(2);
    expect(math.deletions).toBe(1);
    expect(math.binary).toBe(false);
    expect(math.hunks).toHaveLength(1);
    expect(math.hunks[0]!.contextHeading).toBe("export function add(a, b)");
    expect(math.hunks[0]!.lines.map((l) => [l.kind, l.oldLine, l.newLine])).toEqual([
      ["ctx", 1, 1],
      ["del", 2, null],
      ["add", null, 2],
      ["ctx", 3, 3],
      ["add", null, 4],
    ]);

    const renamed = files[1]!;
    expect(renamed.status).toBe("R");
    expect(renamed.oldPath).toBe("src/oldName.ts");
    expect(renamed.path).toBe("src/newName.ts");
    expect(renamed.additions).toBe(1);
    expect(renamed.deletions).toBe(1);

    const bin = files[2]!;
    expect(bin.path).toBe("assets/icon.png");
    expect(bin.status).toBe("A");
    expect(bin.binary).toBe(true);
    expect(bin.hunks).toHaveLength(0);
  });

  it("computes subtle inline word-diff spans for paired del/add lines", () => {
    const { oldSpans, newSpans } = computeInlineDiff(
      "  const total = price * qty;",
      "  const total = price * quantity;",
    );
    expect(oldSpans).toBeDefined();
    expect(newSpans).toBeDefined();
    expect(oldSpans!.filter((s) => s.changed).map((s) => s.text)).toEqual(["qty"]);
    expect(newSpans!.filter((s) => s.changed).map((s) => s.text)).toEqual(["quantity"]);

    // Totally unrelated lines skip inline highlighting to avoid visual noise.
    const unrelated = computeInlineDiff("alpha beta gamma", "12345 67890 !!!");
    expect(unrelated.oldSpans).toBeUndefined();
    expect(unrelated.newSpans).toBeUndefined();
  });

  it("attaches inline diff spans during unified diff parsing", () => {
    const files = parseUnifiedDiff(SAMPLE_MULTI_DIFF);
    const hunk = files[1]!.hunks[0]!;
    const delLine = hunk.lines[0]!;
    const addLine = hunk.lines[1]!;
    expect(delLine.kind).toBe("del");
    expect(addLine.kind).toBe("add");
    expect(delLine.spans?.some((s) => s.changed && s.text.includes("old"))).toBe(true);
    expect(addLine.spans?.some((s) => s.changed && s.text.includes("new"))).toBe(true);
  });

  it("aligns Split view rows cleanly for context, paired edits, and unbalanced add/del runs", () => {
    const diff = [
      "diff --git a/a.ts b/a.ts",
      "--- a/a.ts",
      "+++ b/a.ts",
      "@@ -1,4 +1,6 @@",
      " const a = 1;",
      "-const b = 2;",
      "+const b = 20;",
      "+const c = 30;",
      "+const d = 40;",
      " const e = 5;",
    ].join("\n");
    const file = parseUnifiedDiff(diff)[0]!;
    const rows = buildSplitRows(file.hunks[0]!);
    expect(rows).toHaveLength(5);
    expect(rows[0]!.left?.kind).toBe("ctx");
    expect(rows[0]!.right?.kind).toBe("ctx");
    expect(rows[1]!.left?.text).toBe("const b = 2;");
    expect(rows[1]!.right?.text).toBe("const b = 20;");
    expect(rows[2]!.left).toBeNull();
    expect(rows[2]!.right?.text).toBe("const c = 30;");
    expect(rows[3]!.left).toBeNull();
    expect(rows[3]!.right?.text).toBe("const d = 40;");
    expect(rows[4]!.left?.text).toBe("const e = 5;");
    expect(rows[4]!.right?.text).toBe("const e = 5;");
  });

  it("parses structured backend diff items including truncated and binary notices", () => {
    const files = parseStructuredDiffFiles([
      {
        path: "big.js",
        status: "M",
        additions: 500,
        deletions: 12,
        binary: false,
        truncated: true,
        diff: "diff --git a/big.js b/big.js\n--- a/big.js\n+++ b/big.js\n@@ -1,1 +1,2 @@\n a\n+b\n",
      },
      {
        path: "pic.png",
        status: "A",
        additions: 0,
        deletions: 0,
        binary: true,
        truncated: false,
        diff: "",
      },
      {
        path: "draft.txt",
        status: "?",
        section: "untracked",
        additions: 2,
        deletions: 0,
        binary: false,
        truncated: false,
        diff: "diff --git a/draft.txt b/draft.txt\nnew file mode 100644\n--- /dev/null\n+++ b/draft.txt\n@@ -0,0 +1,2 @@\n+hello\n+world\n",
      },
    ]);

    expect(files).toHaveLength(3);
    expect(files[0]!.truncated).toBe(true);
    expect(files[0]!.additions).toBe(500);
    expect(files[1]!.binary).toBe(true);
    expect(files[2]!.status).toBe("?");
    expect(files[2]!.section).toBe("untracked");
    expect(files[2]!.hunks[0]!.lines).toHaveLength(2);
  });

  it("computes expandable unchanged-line gaps before and between hunks", () => {
    const diff = [
      "diff --git a/app.go b/app.go",
      "--- a/app.go",
      "+++ b/app.go",
      "@@ -10,2 +10,3 @@",
      " line10",
      "+inserted",
      " line11",
      "@@ -30,2 +31,2 @@",
      "-old30",
      "+new31",
      " line31",
    ].join("\n");
    const file = parseUnifiedDiff(diff)[0]!;
    const gap0 = computeGapBeforeHunk(file, 0);
    expect(gap0).toEqual({ newStart: 1, newEnd: 9, oldStart: 1, count: 9 });

    const gap1 = computeGapBeforeHunk(file, 1);
    expect(gap1).toEqual({ newStart: 13, newEnd: 30, oldStart: 12, count: 18 });
  });

  it("handles legacy staged/unstaged/untracked fallback cleanly", () => {
    const files = parseLegacyDiffPayload({
      staged: "diff --git a/s.ts b/s.ts\n--- a/s.ts\n+++ b/s.ts\n@@ -1,1 +1,1 @@\n-a\n+b\n",
      unstaged: "",
      untracked: "new-untracked.md\n",
    });
    expect(files).toHaveLength(2);
    expect(files[0]!.section).toBe("staged");
    expect(files[1]!.status).toBe("?");
    expect(files[1]!.path).toBe("new-untracked.md");
  });
});
