// Wave 1–3 OSS E2E: the MCP catalog card and the settings onboarding surfaces.
//
// A live cmd/workbench-server (loopback default — the catalog routes carry no
// auth gate) and the built shell in headless chromium. DOM-state proofs:
//
//   - /api/v1/catalog/providers and /api/v1/catalog/mcp-presets serve the
//     real catalog (10 named providers; the 1-click MCP preset set) and the
//     Settings MCP tab renders them with zero console errors;
//   - McpCatalogCard groups the presets by category, selecting a preset opens
//     its credential form, and validate invokes the real server flow — a
//     filled form validates (config rendered, never the secret echoed into
//     the DOM readout), an empty required credential fails loudly;
//   - the settings search filter narrows to the MCP section and clears.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const fs = require("fs");
const os = require("os");
const path = require("path");
const { waitForPort } = require("../helpers/oss-stubs");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7923;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;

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

async function startServer(go) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-oss-cat-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-oss-cat-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
    HIRDFORGE_WORKBENCH_TLS_CERT: "",
    HIRDFORGE_WORKBENCH_TLS_KEY: "",
  };
  const proc = spawn(serverBin, [], { env, stdio: "pipe" });
  proc.stdout.on("data", () => {});
  proc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 20000);
  return { proc, dataDir, binDir };
}

let server;
const consoleErrors = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  server = await startServer(go);
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
});

test("catalog APIs serve the real providers and MCP presets", async ({ page }) => {
  page.on("pageerror", (err) => consoleErrors.push(String(err)));

  const providers = await (
    await page.request.get(`${BASE}/api/v1/catalog/providers`)
  ).json();
  expect(Array.isArray(providers.providers)).toBe(true);
  expect(providers.providers.length).toBeGreaterThanOrEqual(10);
  for (const p of providers.providers) {
    expect(p.id).toBeTruthy();
    expect(p.name).toBeTruthy();
  }

  const presets = await (
    await page.request.get(`${BASE}/api/v1/catalog/mcp-presets`)
  ).json();
  expect(Array.isArray(presets.presets)).toBe(true);
  const ids = presets.presets.map((p) => p.id);
  expect(ids).toContain("github");
  expect(ids).toContain("playwright");
  expect(ids).toContain("filesystem");
  for (const p of presets.presets) {
    expect(p.category).toBeTruthy();
    // nil/empty required_env serializes as absent or empty; either way the
    // card's "no credentials needed" path covers it.
    expect(p.required_env ?? []).toBeInstanceOf(Array);
  }

  expect(consoleErrors).toEqual([]);
});

test("MCP catalog card: categories, pick, validate flow, search filter", async ({
  page,
}) => {
  page.on("pageerror", (err) => consoleErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error" && !/409|502|Failed to load resource/.test(msg.text())) {
      consoleErrors.push(msg.text());
    }
  });

  await page.goto(`${BASE}/#settings/mcp`);
  const card = page.locator("[data-mcp-catalog-card]");
  await expect(card).toBeVisible({ timeout: 15000 });

  // The real preset catalog rendered, grouped by category — no empty state,
  // no error banner.
  await expect(card.locator("[data-mcp-catalog-empty]")).toHaveCount(0);
  await expect(card.locator("[data-mcp-catalog-error]")).toHaveCount(0);
  await expect(card.locator("[data-mcp-preset='github']")).toBeVisible();
  await expect(card.locator("[data-mcp-preset='playwright']")).toBeVisible();
  await expect(card.locator("[data-mcp-preset='filesystem']")).toBeVisible();
  const categories = await card
    .locator("[data-mcp-catalog-category]")
    .evaluateAll((els) => els.map((e) => e.getAttribute("data-mcp-catalog-category")));
  expect(categories).toContain("vcs");
  expect(categories.length).toBeGreaterThanOrEqual(3);

  // Selecting a preset opens its credential form (the install flow's first
  // step): the required env input renders, masked for secrets.
  await card.locator("[data-mcp-pick-preset='github']").click();
  const form = card.locator("[data-mcp-preset-form='github']");
  await expect(form).toBeVisible();
  const tokenInput = form.locator("[data-mcp-env-input='GITHUB_PERSONAL_ACCESS_TOKEN']");
  await expect(tokenInput).toBeVisible();
  await expect(tokenInput).toHaveAttribute("type", "password");

  // Validate with the credential filled: the real server flow answers with
  // the launch-ready config; the secret value never rides the validation
  // readout (the UI masks it).
  await tokenInput.fill("ghp_fixture_token_value");
    await form.locator("[data-mcp-validate-preset='github']").click();
    await expect(form.locator("[data-mcp-validation-ok]")).toBeVisible({
      timeout: 15000,
    });
    const generated = form.locator("[data-mcp-generated-config]");
    await expect(generated).toBeVisible();
    await expect(generated).toHaveValue(/mcp\/github/);
    // The server never echoes the secret value back into the config.
    await expect(generated).not.toHaveValue(/ghp_fixture_token_value/);

    // The server's empty-env validation answer is an error shape (names the
    // missing variables, never values). github's token is a true required
    // env var (filesystem's dir rides as an argument, so it always passes).
    const emptyValidate = await page.request.post(
      `${BASE}/api/v1/catalog/mcp-presets/github/validate`,
      { data: { env: {} } },
    );
    expect(emptyValidate.status()).toBe(400);
    const emptyBody = await emptyValidate.json();
    expect(emptyBody.error).toContain("GITHUB_PERSONAL_ACCESS_TOKEN");
    expect(emptyBody.error).not.toContain("ghp_fixture_token_value");

  // The settings search filter narrows to the MCP section, then clears.
  await page.locator("[data-settings-search]").fill("mcp");
  await expect(card).toBeVisible();
  await expect(page.locator("[data-settings-empty]")).toHaveCount(0);
  await page.locator("[data-settings-search]").fill("zzzz-no-such-setting");
  await expect(page.locator("[data-settings-empty]")).toBeVisible();
  await page.locator("[data-settings-clear-filter]").click();
  await expect(card).toBeVisible({ timeout: 10000 });

  expect(consoleErrors).toEqual([]);
});