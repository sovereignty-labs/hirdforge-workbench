// Phase 2 settings-studio DOM pass: the tabbed settings view with its live
// search filter, the theme engine (built-in packs stamp CSS tokens and
// persist), custom JSON theme import (validation error, import, persistence,
// clean delete), and the workspace preferences (root attributes, persistence,
// reset).
//
// Runs the real line: a live cmd/workbench-server, the built web/ shell in
// headless chromium. No model is contacted and no desktop bridge is needed —
// everything under test is client chrome that lives in localStorage and on the
// document root. Each test asserts zero console errors and zero page errors.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7897;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;

// The custom pack imported by test 3: a full ThemePackV1 document, all 14
// tokens present so a strict validator has nothing to reject.
const CUSTOM_THEME = {
  id: "custom-ocean-test",
  name: "Custom Ocean Test",
  author: "Tester",
  description: "E2E test theme",
  mode: "dark",
  schemaVersion: 1,
  tokens: {
    ground: "#0A1622",
    surface: "#102030",
    "surface-2": "#182C40",
    line: "#27415A",
    "line-soft": "#1B3044",
    text: "#E8F4FF",
    "text-2": "#9DB9D4",
    "text-3": "#607C96",
    accent: "#38BDF8",
    "accent-2": "#7DD3FC",
    "accent-ink": "#041A2B",
    good: "#31E0A3",
    warn: "#FF8B5A",
    crit: "#FF6B6B",
  },
};

function goBin() {
  const candidates = [
    process.env.GO,
    path.join(os.homedir(), "sdk", "go", "bin", "go"),
    path.join(os.homedir(), "sdk", "go1.26.0", "bin", "go"),
    "go",
  ].filter(Boolean);
  for (const c of candidates) {
    try {
      execFileSync(c, ["version"], { stdio: "ignore" });
      return c;
    } catch (_) {
      // try next
    }
  }
  test.fail(true, "no go toolchain found; set GO to the go binary");
  return "go";
}

function waitForPort(port, timeoutMs) {
  const deadline = Date.now() + timeoutMs;
  return new Promise((resolve, reject) => {
    const tryOnce = () => {
      const sock = net.connect(port, "127.0.0.1");
      sock.once("connect", () => {
        sock.destroy();
        resolve();
      });
      sock.once("error", () => {
        sock.destroy();
        if (Date.now() > deadline) {
          reject(new Error(`port ${port} not up after ${timeoutMs}ms`));
        } else {
          setTimeout(tryOnce, 100);
        }
      });
    };
    tryOnce();
  });
}

async function startServer(go) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-themes-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-themes-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
  };
  const proc = spawn(serverBin, [], { env, stdio: "pipe" });
  proc.stdout.on("data", () => {});
  proc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 15000);
  return { proc, dataDir, binDir };
}

// Every test shares one server (Playwright gives each test a fresh context, so
// localStorage starts clean per test) and one error collector: a console error
// or a page error anywhere in a test fails that test.
let server;

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  server = await startServer(go);
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
  if (server && server.binDir) {
    fs.rmSync(server.binDir, { recursive: true, force: true });
  }
  if (server && server.dataDir) {
    fs.rmSync(server.dataDir, { recursive: true, force: true });
  }
});

// Attaches the error listeners before anything navigates, so a boot-time fault
// is caught, not just a click-time one. Listeners survive page.reload().
function watchErrors(page) {
  const consoleErrors = [];
  const pageErrors = [];
  page.on("pageerror", (err) => pageErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });
  return { consoleErrors, pageErrors };
}

function assertNoErrors(watched) {
  expect(watched.pageErrors).toEqual([]);
  expect(watched.consoleErrors).toEqual([]);
}

// Reads a CSS custom property off the document root — the token the theme
// engine is supposed to be stamping.
function rootToken(page, name) {
  return page.evaluate(
    (n) =>
      getComputedStyle(document.documentElement).getPropertyValue(n).trim(),
    name
  );
}

test.describe("workbench phase 2: theme engine + settings studio", () => {
  test.describe.configure({ mode: "serial" });

  test("tabbed settings navigation and live search filter", async ({ page }) => {
    const watched = watchErrors(page);
    await page.goto(`${BASE}/#settings`);

    const view = page.locator("[data-settings-view]");
    await expect(view).toBeVisible();
    const nav = page.locator("[data-settings-nav]");
    await expect(nav).toBeVisible();

    // The five category tabs are all offered.
    for (const tab of [
      "all",
      "appearance",
      "preferences",
      "harnesses",
      "shortcuts",
    ]) {
      await expect(page.locator(`[data-settings-tab="${tab}"]`)).toHaveCount(1);
    }

    const appearance = page.locator("[data-appearance-section]");
    const preferences = page.locator("[data-preferences-section]");
    const shortcuts = page.locator("[data-shortcuts-section]");

    // "all" is the default: every section renders at once.
    await expect(appearance).toBeVisible();
    await expect(preferences).toBeVisible();
    await expect(shortcuts).toBeVisible();

    // Appearance tab: only the appearance section survives.
    await page.locator('[data-settings-tab="appearance"]').click();
    await expect(appearance).toBeVisible();
    await expect(preferences).toHaveCount(0);

    // Preferences tab: the sections swap.
    await page.locator('[data-settings-tab="preferences"]').click();
    await expect(preferences).toBeVisible();
    await expect(appearance).toHaveCount(0);

    // Live search narrows the view on its own, over whatever tab is active.
    const search = page.locator("[data-settings-search]");
    await expect(search).toBeVisible();
    await search.fill("shortcuts");
    await expect(shortcuts).toBeVisible();
    await expect(preferences).toHaveCount(0);

    // Clearing the filter and going back to "all" restores both sections.
    await search.fill("");
    await page.locator('[data-settings-tab="all"]').click();
    await expect(appearance).toBeVisible();
    await expect(preferences).toBeVisible();

    assertNoErrors(watched);
  });

  test("built-in theme packs switch CSS tokens and persist across reload", async ({
    page,
  }) => {
    const watched = watchErrors(page);
    await page.goto(`${BASE}/#settings`);

    const html = page.locator("html");
    const grid = page.locator("[data-theme-pack-grid]");
    await expect(grid).toBeVisible();

    const phosphor = page.locator('[data-theme-pack-grid] [data-theme-pack="phosphor"]');
    const amber = page.locator('[data-theme-pack-grid] [data-theme-pack="forge-amber"]');
    await expect(phosphor).toBeVisible();
    await expect(amber).toBeVisible();

    // Phosphor is the default pack: pressed, and it stamps nothing on the
    // root because it *is* the shipped stylesheet.
    await expect(phosphor).toHaveAttribute("aria-pressed", "true");
    await expect(html).not.toHaveAttribute("data-theme-pack");
    const phosphorAccent = await rootToken(page, "--accent");

    // Switching packs stamps the root and re-colours the machine.
    await amber.click();
    await expect(amber).toHaveAttribute("aria-pressed", "true");
    await expect(phosphor).toHaveAttribute("aria-pressed", "false");
    await expect(html).toHaveAttribute("data-theme-pack", "forge-amber");

    const amberAccent = await rootToken(page, "--accent");
    const forgeAmberAccent =
      amberAccent.toLowerCase() === "#f2a93b" || amberAccent !== phosphorAccent;
    expect(forgeAmberAccent).toBe(true);

    // The choice is the operator's, so it survives a reload.
    await page.reload();
    await expect(html).toHaveAttribute("data-theme-pack", "forge-amber");
    await expect(amber).toHaveAttribute("aria-pressed", "true");

    // Back to phosphor clears the attribute rather than stamping "phosphor".
    await phosphor.click();
    await expect(html).not.toHaveAttribute("data-theme-pack", /.+/);
    await expect(phosphor).toHaveAttribute("aria-pressed", "true");

    assertNoErrors(watched);
  });

  test("custom JSON theme validates errors, imports, persists, and deletes cleanly", async ({
    page,
  }) => {
    const watched = watchErrors(page);
    await page.goto(`${BASE}/#settings`);

    // Import is behind a toggle: the JSON field appears when asked for.
    await page.locator("[data-theme-import-toggle]").click();
    const input = page.locator("[data-theme-import-input]");
    await expect(input).toBeVisible();
    const submit = page.locator("[data-theme-import-submit]");
    const error = page.locator("[data-theme-import-error]");

    // Malformed JSON is refused with a visible reason, and nothing is added.
    await input.fill("{not valid json");
    await submit.click();
    await expect(error).toBeVisible();
    await expect(page.locator('[data-theme-pack-grid] [data-theme-pack="custom-ocean-test"]')).toHaveCount(0);

    // A valid ThemePackV1 imports, becomes a gallery card, and activates.
    await input.fill(JSON.stringify(CUSTOM_THEME));
    await submit.click();
    await expect(error).toHaveCount(0);

    const custom = page.locator('[data-theme-pack-grid] [data-theme-pack="custom-ocean-test"]');
    await expect(custom).toBeVisible();
    await expect(custom).toHaveAttribute("aria-pressed", "true");
    await expect(page.locator("html")).toHaveAttribute(
      "data-theme-pack",
      "custom-ocean-test"
    );

    // A custom pack is a stored pack: it is still there after a reload.
    await page.reload();
    await expect(page.locator("html")).toHaveAttribute(
      "data-theme-pack",
      "custom-ocean-test"
    );
    await expect(custom).toBeVisible();

    // Deleting it removes the card, clears the root, and falls back to the
    // built-in default rather than leaving the root pointing at a dead pack.
    await page.locator('[data-theme-delete="custom-ocean-test"]').click();
    await expect(custom).toHaveCount(0);
    await expect(page.locator("html")).not.toHaveAttribute("data-theme-pack", /.+/);
    await expect(page.locator('[data-theme-pack-grid] [data-theme-pack="phosphor"]')).toHaveAttribute(
      "aria-pressed",
      "true"
    );

    assertNoErrors(watched);
  });

  test("workspace preferences stamp root attributes, persist across reload, and reset", async ({
    page,
  }) => {
    const watched = watchErrors(page);
    await page.goto(`${BASE}/#settings`);

    const html = page.locator("html");
    await page.locator('[data-pref-density="compact"]').click();
    await page.locator('[data-pref-font-scale="lg"]').click();
    await page.locator('[data-pref-send-key="mod-enter"]').click();
    await page.locator('[data-pref-toggle="reducedMotion"]').click();

    // The preferences the shell reads are the ones stamped on the root.
    await expect(html).toHaveAttribute("data-density", "compact");
    await expect(html).toHaveAttribute("data-font-scale", "lg");
    await expect(html).toHaveAttribute("data-reduced-motion", "true");
    await expect(page.locator('[data-pref-toggle="reducedMotion"]')).toHaveAttribute(
      "aria-checked",
      "true"
    );

    // All four choices survive a reload, including the one with no root stamp.
    await page.reload();
    await expect(html).toHaveAttribute("data-density", "compact");
    await expect(html).toHaveAttribute("data-font-scale", "lg");
    await expect(html).toHaveAttribute("data-reduced-motion", "true");
    await expect(page.locator('[data-pref-send-key="mod-enter"]')).toHaveAttribute(
      "aria-checked",
      "true"
    );

    // Reset returns to defaults: the root attributes are removed outright,
    // not written back as the default string.
    await page.locator("[data-pref-reset]").click();
    await expect(html).not.toHaveAttribute("data-density");
    await expect(html).not.toHaveAttribute("data-font-scale");
    await expect(html).not.toHaveAttribute("data-reduced-motion");
    await expect(page.locator('[data-pref-density="comfortable"]')).toHaveAttribute(
      "aria-checked",
      "true"
    );

    assertNoErrors(watched);
  });
});
