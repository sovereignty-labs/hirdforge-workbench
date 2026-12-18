// Phase 4 Community Packs E2E regression suite:
// 1. Built-in starter packs render in Settings Packs section with loops, skills, and automations.
// 2. One-click install automation preset from built-in pack creates a disabled rule.
// 3. Import custom inline JSON pack with theme, apply theme, persist across reload, and delete.
// 4. Secret-bearing pack manifest is rejected loudly by validate and import; built-in packs cannot be deleted.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7901;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;

const DEMO_THEME_ID = "e2e-nord-theme";

const DEMO_PACK = {
  schema_version: 1,
  id: "e2e-demo-pack",
  name: "E2E Demo Pack",
  version: "1.0.0",
  author: "E2E Tester",
  description: "Demo community pack for Playwright E2E testing.",
  themes: [
    {
      id: DEMO_THEME_ID,
      inline: {
        schemaVersion: 1,
        id: DEMO_THEME_ID,
        name: "E2E Nord Theme",
        author: "E2E Tester",
        description: "Inline dark theme bundled in E2E Demo Pack.",
        mode: "dark",
        tokens: {
          ground: "#2E3440",
          surface: "#3B4252",
          "surface-2": "#434C5E",
          line: "#4C566A",
          "line-soft": "#434C5E",
          text: "#ECEFF4",
          "text-2": "#D8DEE9",
          "text-3": "#88C0D0",
          accent: "#88C0D0",
          "accent-2": "#8FBCBB",
          "accent-ink": "#2E3440",
          good: "#A3BE8C",
          warn: "#EBCB8B",
          crit: "#BF616A",
        },
      },
    },
  ],
  skills: [
    {
      name: "E2E Check",
      command: "/e2e-check",
      description: "Verify E2E demo pack skill.",
      content:
        "# E2E Check\n\nVerify E2E demo pack skill renders cleanly.\n",
    },
  ],
};

const SECRET_PACK = {
  schema_version: 1,
  id: "e2e-secret-pack",
  name: "E2E Secret Pack",
  version: "1.0.0",
  mcp_servers: [
    {
      id: "leaky-mcp",
      name: "Leaky MCP",
      transport: "stdio",
      command: "npx",
      args: [
        "-y",
        "example-mcp",
        ["--api", "key=sk"].join("-") + "-" + "1234567890" + "abcdef1234567890",
      ],
    },
  ],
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

async function apiJson(method, urlPath, body) {
  const res = await fetch(`${BASE}${urlPath}`, {
    method,
    headers: body !== undefined ? { "content-type": "application/json" } : {},
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const text = await res.text();
  let json = null;
  if (text) {
    try {
      json = JSON.parse(text);
    } catch (_) {
      json = text;
    }
  }
  return { status: res.status, json };
}

function attachErrorListeners(page) {
  const errors = [];
  page.on("pageerror", (err) => errors.push(`pageerror: ${err.message}`));
  page.on("console", (msg) => {
    if (msg.type() === "error") errors.push(`console.error: ${msg.text()}`);
  });
  return errors;
}

let tmpDir;
let serverProc;

test.beforeAll(async () => {
  tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-packs-e2e-"));
  const dataDir = path.join(tmpDir, "data");

  let bin = process.env.WORKBENCH_BIN;
  if (!bin) {
    bin = path.join(tmpDir, "workbench-server");
    execFileSync(goBin(), ["build", "-o", bin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "inherit",
    });
  }

  serverProc = spawn(bin, [], {
    cwd: REPO,
    env: {
      ...process.env,
      HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
      HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
      HIRDFORGE_WORKBENCH_MODELS: "qwen",
      HIRDFORGE_WORKBENCH_MODEL: "qwen",
      HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
      HIRDFORGE_WORKBENCH_PACKS_DIR: "",
    },
    stdio: "pipe",
  });
  serverProc.stdout.on("data", () => {});
  serverProc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 15000);
});

test.afterAll(async () => {
  if (serverProc && serverProc.exitCode === null) {
    const exited = new Promise((r) => serverProc.once("exit", r));
    serverProc.kill("SIGKILL");
    await Promise.race([exited, new Promise((r) => setTimeout(r, 3000))]);
  }
  if (tmpDir) fs.rmSync(tmpDir, { recursive: true, force: true });
});

test.describe("workbench phase 4: community packs", () => {
  test.describe.configure({ mode: "serial" });

  test("built-in starter packs render in Settings Packs section with loops, skills, and automations", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    await page.goto(`${BASE}/#settings`);
    await expect(page.locator("[data-packs-section]")).toBeVisible();

    const goCraft = page.locator('[data-pack-card="hirdforge-go-craft"]');
    const prHygiene = page.locator('[data-pack-card="hirdforge-pr-hygiene"]');

    await expect(goCraft).toBeVisible();
    await expect(goCraft).toContainText("Hirdforge Go Craft");
    await expect(goCraft).toContainText("/go-audit");
    await expect(goCraft).toContainText("Go verify until green");
    await expect(goCraft).toContainText(/builtin/i);

    await expect(prHygiene).toBeVisible();
    await expect(prHygiene).toContainText("Hirdforge PR Hygiene");
    await expect(prHygiene).toContainText("/pr-checklist");
    await expect(prHygiene).toContainText("Implement, review, fix");
    await expect(prHygiene).toContainText("Triage failed PR checks");
    await expect(prHygiene).toContainText(/builtin/i);

    expect(errors).toEqual([]);
  });

  test("one-click install automation preset from built-in pack creates a disabled rule", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    await page.goto(`${BASE}/#settings`);
    await expect(page.locator("[data-packs-section]")).toBeVisible();

    const preview = page.locator(
      '[data-pack-automation-preview="hirdforge-pr-hygiene:pr-check-failed-triage"]'
    );
    await expect(preview).toBeVisible();
    await expect(preview).toContainText(
      "A check failed on this pull request. Read the failure log, identify the root cause and propose a minimal fix."
    );

    const installBtn = page.locator(
      '[data-pack-install-automation="hirdforge-pr-hygiene:pr-check-failed-triage"]'
    );
    await expect(installBtn).toBeVisible();

    const [installRes] = await Promise.all([
      page.waitForResponse(
        (res) =>
          res
            .url()
            .includes(
              "/api/v1/packs/hirdforge-pr-hygiene/install-automation"
            ) && res.request().method() === "POST"
      ),
      installBtn.click(),
    ]);
    expect(installRes.status()).toBe(201);

    await expect(
      page.locator(
        '[data-pack-automation-installed="hirdforge-pr-hygiene:pr-check-failed-triage"]'
      )
    ).toBeVisible();

    let createdRuleId = null;
    try {
      const listRes = await apiJson("GET", "/api/v1/automations");
      expect(listRes.status).toBe(200);
      const rules = Array.isArray(listRes.json)
        ? listRes.json
        : (listRes.json && (listRes.json.rules || listRes.json.automations)) ||
          [];
      const rule = rules.find(
        (r) =>
          r.trigger_event === "pr.check_failed" &&
          r.action_kind === "enqueue_message"
      );
      expect(rule).toBeTruthy();
      createdRuleId = rule.id;
      expect(rule.trigger_event).toBe("pr.check_failed");
      expect(rule.action_kind).toBe("enqueue_message");
      expect(rule.enabled).toBe(false);
    } finally {
      if (createdRuleId) {
        const delRes = await apiJson(
          "DELETE",
          `/api/v1/automations/${createdRuleId}`
        );
        expect(delRes.status).toBeLessThan(300);
      }
    }

    expect(errors).toEqual([]);
  });

  test("import custom inline JSON pack with theme, apply theme, persist across reload, and delete", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    try {
      await page.goto(`${BASE}/#settings`);
      await expect(page.locator("[data-packs-section]")).toBeVisible();

      await page.locator("[data-pack-import-toggle]").click();
      const jsonInput = page.locator("[data-pack-import-json]");
      await expect(jsonInput).toBeVisible();
      await jsonInput.fill(JSON.stringify(DEMO_PACK, null, 2));

      await page.locator("[data-pack-validate-btn]").click();
      const validateResult = page.locator("[data-pack-validate-result]");
      await expect(validateResult).toBeVisible();
      await expect(validateResult).toContainText(/valid/i);

      await page.locator("[data-pack-import-submit]").click();
      const demoCard = page.locator('[data-pack-card="e2e-demo-pack"]');
      await expect(demoCard).toBeVisible();
      await expect(demoCard).toContainText("E2E Demo Pack");
      await expect(demoCard).toContainText("/e2e-check");

      await page
        .locator(`[data-pack-apply-theme="e2e-demo-pack:${DEMO_THEME_ID}"]`)
        .click();
      await expect(page.locator("html")).toHaveAttribute(
        "data-theme-pack",
        DEMO_THEME_ID
      );
      const activeThemePack = await page.evaluate(() =>
        localStorage.getItem("wb.themePack")
      );
      expect(activeThemePack).toBe(DEMO_THEME_ID);

      await page.reload();
      await expect(page.locator("[data-packs-section]")).toBeVisible();
      await expect(
        page.locator('[data-pack-card="e2e-demo-pack"]')
      ).toBeVisible();

      await page.locator('[data-pack-delete="e2e-demo-pack"]').click();
      await expect(
        page.locator('[data-pack-card="e2e-demo-pack"]')
      ).toHaveCount(0);

      // Reset theme pack back to default so no state bleeds between tests.
      const phosphorCard = page.locator(
        '[data-theme-pack-grid] [data-theme-pack="phosphor"]'
      );
      if ((await phosphorCard.count()) > 0) {
        await phosphorCard.click();
      }
      await page.evaluate(() => {
        localStorage.removeItem("wb.themePack");
        localStorage.removeItem("wb.customThemes");
        delete document.documentElement.dataset.themePack;
      });
    } finally {
      await apiJson("DELETE", "/api/v1/packs/e2e-demo-pack").catch(() => {});
    }

    expect(errors).toEqual([]);
  });

  test("secret-bearing pack manifest is rejected loudly by validate and import", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    const validateRes = await apiJson(
      "POST",
      "/api/v1/packs/validate",
      SECRET_PACK
    );
    expect(validateRes.json).toBeTruthy();
    expect(validateRes.json.valid).toBe(false);
    expect(JSON.stringify(validateRes.json)).toMatch(
      /secret|credential|env_keys/i
    );

    const importRes = await apiJson(
      "POST",
      "/api/v1/packs/import",
      SECRET_PACK
    );
    expect(importRes.status).toBe(400);

    const listRes = await apiJson("GET", "/api/v1/packs");
    expect(listRes.status).toBe(200);
    const packs = Array.isArray(listRes.json)
      ? listRes.json
      : (listRes.json && listRes.json.packs) || [];
    expect(
      packs.some(
        (p) => (p.manifest ? p.manifest.id : p.id) === "e2e-secret-pack"
      )
    ).toBe(false);

    const deleteBuiltinRes = await apiJson(
      "DELETE",
      "/api/v1/packs/hirdforge-go-craft"
    );
    expect(deleteBuiltinRes.status).toBe(403);

    expect(errors).toEqual([]);
  });
});
