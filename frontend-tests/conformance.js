// Phase 8 — the in-repo conformance gate (Task 8.2).
//
// Mirrors the house design-system `tasks_frontend` assertions (the canonical enforcement,
// agent-layer/benchmark/tasks_frontend.py) so the two cannot drift: the built
// web build must (a) carry no retired-palette hex, (b) define the locked token
// set in both skins with the `data-theme` override declared AFTER the
// `prefers-color-scheme` media query, (c) keep the operator/machine colour law
// (held/pending = warm, done/evidence/live = cool phosphor, a machine fault =
// crit), and (d) render headless with zero console errors.
//
// Run: node frontend-tests/conformance.js
// Exits 0 on green, 1 on any failure. No fleet contact; it serves the built
// dist locally and drives headless chromium (Playwright, already a dep here).

"use strict";

const fs = require("fs");
const path = require("path");
const http = require("http");
const os = require("os");

const REPO = path.resolve(__dirname, "..");
const DIST = path.join(REPO, "web", "dist");

// --- ground truth: the locked token set (DESIGN.md / groundly) --------------
// The house palette (re-tuned 2026-10-05). crit was ratified 2026-09-10 from
// the groundly repo (the house source); the light palette moved to a calm matte
// sage-stone daylight scheme with WCAG AA (>= 4.5:1) contrast in both skins,
// and dark text-3 was lifted from the AA-failing #5E726D to #7A918B.
const DARK = {
  ground: "#0E1417", surface: "#141D20", "surface-2": "#1B2629",
  line: "#273A3B", "line-soft": "#1E2B2D",
  text: "#E6F1EE", "text-2": "#A4B8B3", "text-3": "#88A09A",
  accent: "#31E0A3", "accent-2": "#5BEFBE", "accent-ink": "#04231A",
  good: "#31E0A3", warn: "#FF8B5A", crit: "#FF6B6B",
};
const LIGHT = {
  ground: "#D9E4DF", surface: "#E5EEEA", "surface-2": "#CCDAD4",
  line: "#AEBFB8", "line-soft": "#C1D1CB",
  text: "#0E1F1A", "text-2": "#2C433C", "text-3": "#3B524B",
  accent: "#0A7A58", "accent-2": "#0D8F68", "accent-ink": "#F5FAF8",
  good: "#0A7A58", warn: "#B55422", crit: "#C83238",
};
// The retired palette (the design system's FORBIDDEN set). Any of these is a hard fail.
const FORBIDDEN = [
  "#B25E36", "#D08453",
  "#F1F1F4", "#141319", "#FBFBFC", "#1B1A21",
  "#EAEAEF", "#232128", "#DEDCE4", "#332F3B",
  "#211F28", "#ECE8E3", "#57525F", "#A8A2B0",
  "#8B8694", "#736E7C", "#3E9E6D", "#63BC8C",
  "#B98A22", "#E0B455", "#CC4E3B", "#E2664F",
];

let failures = 0;
function check(name, ok, detail) {
  if (ok) {
    process.stdout.write(`  ok   ${name}\n`);
  } else {
    failures++;
    process.stdout.write(`  FAIL ${name}${detail ? " — " + detail : ""}\n`);
  }
}

function findBuiltCss() {
  const assets = path.join(DIST, "assets");
  if (!fs.existsSync(assets)) return null;
  const css = fs
    .readdirSync(assets)
    .filter((f) => f.endsWith(".css"))
    .map((f) => path.join(assets, f));
  return css.length > 0 ? css : null;
}

// ---------------------------------------------------------------- static CSS
function staticChecks(css) {
  process.stdout.write("static CSS checks (built dist):\n");
  const low = css.toLowerCase();
  const hexes = new Set(
    (css.match(/#[0-9a-fA-F]{6}/g) || []).map((h) => h.toUpperCase())
  );

  // (a) No retired palette.
  const bad = [...hexes].filter((h) =>
    FORBIDDEN.some((f) => f.toUpperCase() === h)
  );
  check("no retired-palette hex", bad.length === 0, `found ${bad.join(", ")}`);

  // (b) The locked token set is present in both skins.
  for (const [skin, tokens] of [["dark", DARK], ["light", LIGHT]]) {
    const missing = Object.entries(tokens).filter(
      ([, v]) => !hexes.has(v.toUpperCase())
    );
    check(
      `${skin} locked tokens present`,
      missing.length === 0,
      `missing ${missing.map(([k]) => k).join(", ")}`
    );
  }

  // (b2) The data-theme override is declared AFTER the media query (so an
  // explicit viewer toggle wins).
  const iMedia = low.indexOf("prefers-color-scheme");
  const iAttr = low.indexOf("data-theme=");
  check(
    "data-theme override after the media query",
    iMedia !== -1 && iAttr !== -1 && iAttr > iMedia,
    `media@${iMedia} attr@${iAttr}`
  );

  // (c) The operator/machine law, asserted in the CSS:
  //   held/pending = warm (--warn); done/evidence/live = cool (--good);
  //   a machine fault (a failed tool call) = crit.
  function ruleContains(selector, token) {
    // Find the selector's rule body and check it references the token.
    const idx = low.indexOf(selector);
    if (idx === -1) return false;
    const body = low.slice(idx, idx + 400);
    return body.includes(`var(${token})`);
  }
  check("law: a failed tool call (.dot-err) is crit", ruleContains(".dot-err", "--crit"));
  check("law: the denial text (.denied-text) is crit", ruleContains(".denied-text", "--crit"));
  check("law: the error banner (.banner) is crit", ruleContains(".banner", "--crit"));
  check("law: the stop button (.btn-stop) stays warm (operator action)", ruleContains(".btn-stop", "--warn"));
  check("law: a pending held card (.held-card) is warm", ruleContains(".held-card", "--warn"));
  check("law: the held rail stripe (.thread-row.held) is warm", ruleContains(".thread-row.held", "--warn"));
  check("law: a live dot (.dot-live) is cool phosphor", ruleContains(".dot-live", "--good"));
  check("law: an evidence chip (.chip-ev) is cool phosphor", ruleContains(".chip-ev", "--good"));
}

// ------------------------------------------------------- headless render
async function renderChecks() {
  process.stdout.write("headless render checks (chromium):\n");
  const { chromium } = require("playwright");

  // A minimal backend: serve the built dist and answer the app's load-time
  // API call with an empty project list (so the app renders its empty state
  // and opens no per-thread WS — no socket failures to attribute).
  const server = http.createServer((req, res) => {
    const url = req.url.split("?")[0];
    if (url === "/api/v1/projects") {
      res.writeHead(200, { "content-type": "application/json" });
      res.end("[]");
      return;
    }
    if (url.startsWith("/api/")) {
      res.writeHead(200, { "content-type": "application/json" });
      res.end("[]");
      return;
    }
    let p = url === "/" ? "/index.html" : url;
    const file = path.join(DIST, p);
    if (!file.startsWith(DIST) || !fs.existsSync(file) || fs.statSync(file).isDirectory()) {
      // SPA fallback: serve index.html for unknown non-API routes.
      const idx = path.join(DIST, "index.html");
      res.writeHead(200, { "content-type": "text/html" });
      res.end(fs.readFileSync(idx));
      return;
    }
    const ext = path.extname(file);
    const types = {
      ".js": "text/javascript",
      ".css": "text/css",
      ".html": "text/html",
      ".svg": "image/svg+xml",
      ".png": "image/png",
      ".webmanifest": "application/manifest+json",
    };
    res.writeHead(200, { "content-type": types[ext] || "application/octet-stream" });
    res.end(fs.readFileSync(file));
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  const port = server.address().port;
  const base = `http://127.0.0.1:${port}`;

  const executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined;
  const browser = await chromium.launch(
    executablePath ? { executablePath, args: ["--no-sandbox"] } : undefined,
  );
  try {
    for (const [skin, tokens] of [["dark", DARK], ["light", LIGHT]]) {
      const page = await browser.newPage({ viewport: { width: 1280, height: 800 } });
      const errors = [];
      const pageErrors = [];
      page.on("console", (m) => {
        if (m.type() === "error") errors.push(m.text());
      });
      page.on("pageerror", (e) => pageErrors.push(String(e)));
      await page.emulateMedia({ colorScheme: skin });
      if (skin === "light") {
        await page.addInitScript(() => {
          localStorage.setItem("wb.theme", "light");
        });
      }
      await page.goto(base, { waitUntil: "networkidle" });
      await page.waitForTimeout(400);

      check(`${skin}: zero console errors`, errors.length === 0, errors.slice(0, 3).join(" | "));
      check(`${skin}: zero page errors`, pageErrors.length === 0, pageErrors.slice(0, 3).join(" | "));

      // The computed tokens on :root must resolve to the locked values.
      const computed = await page.evaluate(() => {
        const s = getComputedStyle(document.documentElement);
        const pick = (n) => s.getPropertyValue(n).trim();
        return {
          ground: pick("--ground"), surface: pick("--surface"),
          "surface-2": pick("--surface-2"), line: pick("--line"),
          "line-soft": pick("--line-soft"), text: pick("--text"),
          "text-2": pick("--text-2"), "text-3": pick("--text-3"),
          accent: pick("--accent"), "accent-2": pick("--accent-2"),
          "accent-ink": pick("--accent-ink"), good: pick("--good"),
          warn: pick("--warn"), crit: pick("--crit"),
        };
      });
      const norm = (c) =>
        Object.fromEntries(Object.entries(c).map(([k, v]) => [k, v.toUpperCase()]));
      const c = norm(computed);
      const mismatches = Object.entries(tokens).filter(
        ([k, v]) => c[k] !== v.toUpperCase()
      );
      check(
        `${skin}: computed tokens resolve to the locked set`,
        mismatches.length === 0,
        mismatches.map(([k, v]) => `${k}=${c[k]} want ${v}`).join(", ")
      );
      await page.close();
    }
  } finally {
    await browser.close();
    server.close();
  }
}

async function main() {
  const cssFiles = findBuiltCss();
  if (!cssFiles) {
    process.stdout.write("FAIL no built CSS found in web/dist/assets — run: cd web && npm run build\n");
    process.exit(1);
  }
  const css = cssFiles.map((f) => fs.readFileSync(f, "utf8")).join("\n");
  staticChecks(css);
  await renderChecks();
  process.stdout.write(
    failures === 0 ? "\nconformance: GREEN\n" : `\nconformance: ${failures} FAILURE(S)\n`
  );
  process.exit(failures === 0 ? 0 : 1);
}

main().catch((e) => {
  process.stdout.write(`conformance: ERROR ${e && e.stack ? e.stack : e}\n`);
  process.exit(1);
});
