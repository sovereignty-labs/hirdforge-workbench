// Vitest suite for Full-Suite Polish PR 2 — Design Studio Viewport, Theme &
// Clean UX. Covers the five QA fixes:
//   P1 #02  Desktop 1440 preview clipping (safe centering in design.css)
//   P2 #05  Light/Dark preview theme consistency (color-scheme injection)
//   P2 #12  Explicit bound-thread pill + one-click "New design thread"
//   P2 #13  Plain-English empty state (no html_render / --warn / --crit /
//           "Back to Projects → Swarm" jargon)
//   P2 #14  Single-revision "v1" deduplication (one pill, no duplicated
//           version selector)

import { renderToStaticMarkup } from "react-dom/server";
import { beforeAll, describe, expect, it } from "vitest";
import type {
  Project,
  Thread,
  VisualArtifact,
  PreviewStatusResponse,
} from "./api";
import {
  DesignSidebar,
  DesignStudio,
  injectPreviewTheme,
  PREVIEW_THEME_OVERRIDE_CSS,
  type DesignStudioProps,
} from "./DesignStudio";
import "./design.css";
// Vite `?raw` imports: load the CSS source and TSX source as plain strings
// for static assertions (no @types/node needed — see vitest.config.ts).
import APP_TSX_RAW from "./App.tsx?raw";
import DESIGN_CSS_RAW from "./design.css?raw";
import DESIGN_TSX_RAW from "./DesignStudio.tsx?raw";

/* -------------------------------------------------------------------------- */
/* Fixtures                                                                    */
/* -------------------------------------------------------------------------- */

const PROJECT: Project = {
  id: "p_1_test",
  name: "workbench",
  path: "/srv/repos/workbench",
  is_git_repo: true,
  default_model: "",
  created_at: "2026-01-01T00:00:00Z",
  sort_key: 0,
};

function makeThread(overrides: Partial<Thread> = {}): Thread {
  return {
    id: "th_design1",
    project_id: "p_1_test",
    title: "Add multiply feature",
    branch: "wb/coding/multiply",
    base_branch: "main",
    worktree_path: "/srv/wt/th_design1",
    session: null,
    created_at: "2026-01-01T00:00:00Z",
    ...overrides,
  };
}

function makeArtifact(
  id: string,
  overrides: Partial<VisualArtifact> = {},
): VisualArtifact {
  return {
    id,
    thread_id: "th_design1",
    title: "Login screen",
    height: 800,
    byte_length: 1024,
    created_at: "2026-01-01T00:00:00Z",
    html_url: `/api/v1/artifacts/${id}/html`,
    ...overrides,
  };
}

const PREVIEW_STATUS: PreviewStatusResponse = {
  available: false,
  thread_id: "th_design1",
  tabs: [],
  profiles: [],
  default_profile_id: "default",
};

function makeProps(overrides: Partial<DesignStudioProps> = {}): DesignStudioProps {
  return {
    project: PROJECT,
    thread: makeThread(),
    artifacts: [],
    selectedArtifactId: null,
    onSelectArtifact: () => {},
    stageKind: "mockup",
    onSelectStageKind: () => {},
    previewStatus: PREVIEW_STATUS,
    onPreviewStatusChange: () => {},
    onPreviewError: () => {},
    isWorking: false,
    onSendFeedback: async () => {},
    onStopTurn: async () => {},
    onBackToProjects: () => {},
    onNewDesignThread: () => {},
    ...overrides,
  };
}

// Vitest runs in pure Node (no jsdom, no @types/node — see vitest.config.ts).
// DesignStudio's theme detection reads `document.documentElement.dataset`
// during render, so stub the minimal surface it touches. (No `window` stub:
// react-dom/server must still see a server environment.)
beforeAll(() => {
  (globalThis as unknown as { document?: unknown }).document = {
    documentElement: { dataset: {} },
  };
});

function renderStudio(overrides: Partial<DesignStudioProps> = {}): string {
  return renderToStaticMarkup(<DesignStudio {...makeProps(overrides)} />);
}

/* -------------------------------------------------------------------------- */
/* Fix 1 (P1 #02): safe centering — no negative overflow when the            */
/* 1440px preview frame is wider than the ~992px stage                       */
/* -------------------------------------------------------------------------- */

describe("P1 #02 — Desktop 1440 preview safe centering", () => {
  it("scroll container never centers overflowing content", () => {
    const css = DESIGN_CSS_RAW.replace(/\/\*[\s\S]*?\*\//g, "");
    const scrollRule = css.match(/\.design-stage-scroll\s*\{[^}]*\}/s);
    expect(scrollRule, ".design-stage-scroll rule exists").toBeTruthy();
    const rule = scrollRule![0];
    // Never `align-items: center` (the clipping root cause) and it overflows.
    expect(rule).not.toMatch(/align-items:\s*center/);
    expect(rule).toMatch(/align-items:\s*flex-start/);
    expect(rule).toMatch(/overflow:\s*auto/);
  });

  it("frame shell centers via margin-inline: auto (collapses to 0 on overflow)", () => {
    const css = DESIGN_CSS_RAW;
    const shellRule = css.match(/\.design-frame-shell\s*\{[^}]*\}/s);
    expect(shellRule, ".design-frame-shell rule exists").toBeTruthy();
    // margin-inline: auto centers when narrower, contributes ZERO left
    // overflow when wider — so scrollLeft 0 always shows the true left edge.
    expect(shellRule![0]).toMatch(/margin-inline:\s*auto/);
  });

  it("1440px desktop preset frame is a fixed width, not scaled into overflow", () => {
    const css = DESIGN_CSS_RAW;
    // The fixed-width frame classes must exist for the safe-centering rule
    // to act on (Desktop 1440 = 1440px wide frame inside a narrower stage).
    expect(css).toMatch(/\.design-frame-shell-fit/);
    expect(css).toMatch(/margin-inline:\s*auto/);
  });
});

/* -------------------------------------------------------------------------- */
/* Fix 2 (P2 #05): Light/Dark preview theme consistency                      */
/* -------------------------------------------------------------------------- */

describe("P2 #05 — preview theme injection", () => {
  it("injects a light color-scheme meta, style, and <html> attributes into <head> docs", () => {
    const out = injectPreviewTheme(
      "<!doctype html><html><head><title>x</title></head><body>hi</body></html>",
      "light",
    );
    expect(out).toContain('<meta name="color-scheme" content="light">');
    expect(out).toContain('id="workbench-preview-theme"');
    expect(out).toMatch(/<html[^>]*data-workbench-preview-theme="light"/);
    expect(out).toMatch(/<html[^>]*style="color-scheme:\s*light"/);
  });

  it("injects dark color-scheme and <html> attributes for the dark toggle", () => {
    const out = injectPreviewTheme(
      '<!doctype html><html lang="en" style="margin: 0" data-theme="light"><head></head><body>hi</body></html>',
      "dark",
    );
    expect(out).toContain('<meta name="color-scheme" content="dark">');
    expect(out).toMatch(/<html[^>]*lang="en"/);
    expect(out).toMatch(/<html[^>]*data-workbench-preview-theme="dark"/);
    expect(out).toMatch(/<html[^>]*data-theme="dark"/);
    expect(out).toMatch(/<html[^>]*style="margin: 0;\s*color-scheme:\s*dark"/);
  });

  it("never corrupts literal <head> or <html> strings inside <script> tags", () => {
    const scriptPayload = 'const x = "<head>"; const y = "<html>"; const mq = "(prefers-color-scheme: dark)";';
    const fullDoc = `<!doctype html><html><head><title>x</title></head><body><script>${scriptPayload}</script></body></html>`;
    const outDoc = injectPreviewTheme(fullDoc, "light");
    expect(outDoc).toContain(`<script>${scriptPayload}</script>`);
    expect(outDoc).toMatch(/<html[^>]*data-workbench-preview-theme="light"/);

    // Also when the document has NO real <head> (only the literal inside <script>):
    const scriptOnly = `<script>${scriptPayload}</script><p>hello</p>`;
    const outFrag = injectPreviewTheme(scriptOnly, "light");
    expect(outFrag).toContain(`<script>${scriptPayload}</script>`);
    expect(outFrag).toMatch(/<body><script>.*<\/script><p>hello<\/p><\/body>/);
  });

  it("disables @media (prefers-color-scheme: dark) inside <style> when Light preview is forced", () => {
    const doc = [
      "<!doctype html><html><head><style>",
      "@media (prefers-color-scheme: dark) { body { color: #fff; background: #000; } }",
      "@media (prefers-color-scheme: light) { body { color: #111; background: #fff; } }",
      "@media screen and (prefers-color-scheme: dark) { .card { border-color: #333; } }",
      "</style></head><body>hi</body></html>",
    ].join("");

    const lightOut = injectPreviewTheme(doc, "light");
    expect(lightOut).not.toContain("(prefers-color-scheme: dark)");
    expect(lightOut).toContain("@media not all { body { color: #fff; background: #000; } }");
    expect(lightOut).toContain("@media all { body { color: #111; background: #fff; } }");
    expect(lightOut).toContain("@media screen and (max-width: 0px) and (min-width: 1px)");

    const darkOut = injectPreviewTheme(doc, "dark");
    expect(darkOut).not.toContain("(prefers-color-scheme: light)");
    expect(darkOut).toContain("@media all { body { color: #fff; background: #000; } }");
    expect(darkOut).toContain("@media not all { body { color: #111; background: #fff; } }");
    expect(darkOut).toContain("@media screen { .card { border-color: #333; } }");
  });

  it("preserves separating space for minified @media(prefers-color-scheme:dark)", () => {
    const doc =
      "<!doctype html><html><head><style>@media(prefers-color-scheme:dark){body{color:#fff}}</style></head><body>hi</body></html>";
    const lightOut = injectPreviewTheme(doc, "light");
    expect(lightOut).toContain("@media not all{body{color:#fff}}");
    expect(lightOut).not.toContain("@medianot");

    const darkOut = injectPreviewTheme(doc, "dark");
    expect(darkOut).toContain("@media all{body{color:#fff}}");
    expect(darkOut).not.toContain("@mediaall");
  });

  it("preserves single-quoted style attributes containing double quotes on <html>", () => {
    const doc =
      `<!doctype html><html style='font-family:"Open Sans"'><head></head><body>hi</body></html>`;
    const out = injectPreviewTheme(doc, "light");
    expect(out).toContain(`style='font-family:"Open Sans"; color-scheme: light'`);
    expect(out).toMatch(/<html[^>]*data-workbench-preview-theme="light"/);
  });

  it("handles headless documents by wrapping them with theme scaffolding", () => {
    const out = injectPreviewTheme("<p>just markup</p>", "light");
    expect(out).toContain('<meta name="color-scheme" content="light">');
    expect(out).toContain('data-workbench-preview-theme="light"');
    expect(out).toContain("style=\"color-scheme: light\"");
    expect(out).toMatch(/<body>/);
  });

  it("override CSS neutralizes prefers-color-scheme with explicit surface/foreground vars", () => {
    // The override must pin the base surfaces & foreground so artifacts using
    // @media (prefers-color-scheme) still read correctly under the chosen
    // preview theme (no unreadable low-contrast headings).
    expect(PREVIEW_THEME_OVERRIDE_CSS).toMatch(/--surface/);
    expect(PREVIEW_THEME_OVERRIDE_CSS).toMatch(/--text/);
    expect(PREVIEW_THEME_OVERRIDE_CSS).toMatch(/--ground/);
    expect(PREVIEW_THEME_OVERRIDE_CSS).toMatch(/color-scheme/);
  });

  it("studio frame mounts the themed artifact wrapper (iframe renders after load)", () => {
    const html = renderStudio({
      artifacts: [makeArtifact("art_1")],
      selectedArtifactId: "art_1",
    });
    expect(html).toContain("design-iframe-wrap");
    expect(html).toContain("design-frame-loading");
    // SandboxedArtifactFrame composes injectPreviewTheme(html, previewTheme)
    // for the srcDoc — verified by the pure-function tests above plus the
    // wiring check below.
    const src = DESIGN_TSX_RAW;
    expect(src).toMatch(/srcDoc=\{injectPreviewTheme\(html, previewTheme\)\}/);
  });
});

/* -------------------------------------------------------------------------- */
/* Fix 3 (P2 #12): explicit bound thread + one-click "New design thread"     */
/* -------------------------------------------------------------------------- */

describe("P2 #12 — explicit thread binding & new design thread action", () => {
  it("toolbar shows a thread pill naming the bound conversation", () => {
    const html = renderStudio();
    expect(html).toContain("design-thread-pill");
    expect(html).toMatch(/Thread:/);
    expect(html).toContain("Add multiply feature");
  });

  it("sidebar rail surfaces the bound thread indicator", () => {
    const src = DESIGN_TSX_RAW;
    // The rail (DesignSidebar) shows the bound-thread block next to the
    // toolbar pill, so the binding is visible from both surfaces.
    expect(src).toMatch(/design-rail-thread/);
    expect(src).toMatch(/Design prompts go to/);
  });

  it("sidebar rail renders exactly one .design-rail-thread with exact thread title", () => {
    const sidebarHtml = renderToStaticMarkup(
      <DesignSidebar
        project={PROJECT}
        thread={makeThread({ title: "Promoted feature title" })}
        artifacts={[]}
        selectedArtifactId={null}
        previewStatus={PREVIEW_STATUS}
        stageKind="mockup"
        onSelectArtifact={() => {}}
        onSelectStageKind={() => {}}
        onNewMockup={() => {}}
        onOpenLiveUrl={() => {}}
        onBackToProjects={() => {}}
        onNewDesignThread={() => {}}
      />,
    );
    // Strict E2E contract (workbench-four-modes.spec.js:476):
    // `.design-rail-thread` appears once and contains ONLY the thread title.
    const matches = Array.from(
      sidebarHtml.matchAll(/<div[^>]*class="design-rail-thread"[^>]*>([\s\S]*?)<\/div>/g),
    );
    expect(matches).toHaveLength(1);
    expect(matches[0][1]).toBe("Promoted feature title");
    // The toolbar indicator beneath actions uses a distinct class.
    expect(sidebarHtml).toContain('class="design-toolbar-thread"');
  });

  it("App.tsx upserts newly created design threads into state immediately", () => {
    // Regression guard for P2 #12: handleNewDesignThread must upsert into
    // `threads` state alongside `setSelectedThread` so `activeDesignThread`
    // is immediately non-null and ready for feedback submission.
    expect(APP_TSX_RAW).toMatch(/const handleNewDesignThread = useCallback/);
    expect(APP_TSX_RAW).toMatch(/onNewDesignThread=\{handleNewDesignThread\}/);
    const fnMatch = APP_TSX_RAW.match(
      /const handleNewDesignThread = useCallback\(([\s\S]*?)\n  \}, \[/,
    );
    expect(fnMatch, "handleNewDesignThread exists").toBeTruthy();
    const body = fnMatch![1];
    expect(body).toContain("api.createThread");
    expect(body).toContain("setThreads");
    expect(body).toContain("setSelectedThread");
    expect(body).toContain("refreshThreads");
  });

  it("empty state offers a 'New design thread' action when a thread is bound", () => {
    const html = renderStudio(); // no artifacts selected -> empty state
    expect(html).toContain("design-new-thread-btn");
    expect(html).toMatch(/New design thread/i);
  });

  it("does not show the new-thread button when no thread is bound", () => {
    const html = renderStudio({ thread: null });
    expect(html).not.toContain("design-new-thread-btn");
    // And no stray "Thread:" pill either.
    expect(html).not.toContain("design-thread-pill");
  });
});

/* -------------------------------------------------------------------------- */
/* Fix 4 (P2 #13): plain-English empty state, zero internal jargon           */
/* -------------------------------------------------------------------------- */

describe("P2 #13 — plain-English empty state", () => {
  it("empty state invites a description in friendly language", () => {
    const html = renderStudio();
    expect(html).toMatch(/Describe a layout, screen, or component/i);
    expect(html).toMatch(/live interactive preview/i);
  });

  it("source has zero leaked internal jargon in user-facing copy", () => {
    const src = DESIGN_TSX_RAW;
    // Internal tool/flag names must never leak into rendered copy (in either
    // DesignStudio.tsx or App.tsx's New Mockup composer seed).
    expect(src).not.toContain("html_render");
    expect(APP_TSX_RAW).not.toContain("html_render");
    expect(src).not.toContain("Back to Projects → Swarm");
    // `--warn` / `--crit` may only appear as CSS custom properties
    // (definitions / var() uses), never as prose in a sentence.
    const proseLeaks = src
      .split("\n")
      .filter((l: string) => /--warn|--crit/.test(l))
      .filter((l: string) => !/var\(--|--warn:|--crit:|:var|--warn,|--crit,/.test(l));
    expect(proseLeaks, `jargon leaks: ${proseLeaks.join(" | ")}`).toEqual([]);
  });

  it("navigation reads 'Back to Projects' (no Swarm suffix)", () => {
    const html = renderStudio();
    expect(html).toContain("Back to Projects");
    expect(html).not.toContain("Back to Projects → Swarm");
  });
});

/* -------------------------------------------------------------------------- */
/* Fix 5 (P2 #14): single-revision v1 deduplication                          */
/* -------------------------------------------------------------------------- */

describe("P2 #14 — v1 version badge deduplication", () => {
  it("single revision renders exactly one v1 pill and no version row", () => {
    const html = renderStudio({
      artifacts: [makeArtifact("art_1")],
      selectedArtifactId: "art_1",
    });
    const v1Count = (html.match(/\bv1\b/g) ?? []).length;
    expect(v1Count).toBe(1);
    // No duplicated one-item version selector row.
    expect(html).not.toContain("design-version-select");
    expect(html).not.toContain("design-rev-row");
  });

  it("multiple revisions still show the version selector", () => {
    const html = renderStudio({
      artifacts: [
        makeArtifact("art_1", { created_at: "2026-01-01T00:00:00Z" }),
        makeArtifact("art_1", {
          id: "art_2",
          created_at: "2026-01-02T00:00:00Z",
        }),
      ],
      selectedArtifactId: "art_1",
    });
    expect(html).toContain("design-version-select");
    // The toolbar's multi-version selector row (design-rev-row is the rail's).
    expect(html).toContain("design-version-pill");
  });

  it("sidebar gates the latest-rev badge and rev row behind revisions > 1", () => {
    const src = DESIGN_TSX_RAW;
    // Both sidebar dedupe points guard on stack.revisions.length > 1, so a
    // single-revision stack renders exactly one clean "v1" head pill.
    const guards = src.match(/stack\.revisions\.length > 1/g) ?? [];
    expect(guards.length).toBeGreaterThanOrEqual(2);
  });
});