// Phase 3 Bounded Loops & Event Automations E2E regression suite:
// 1. Bounded loop verify-until-green runs from thread UI and completes cleanly.
// 2. Automation rules CRUD, toggle, dry-run test, and delete from Settings UI.
// 3. Live automation triggers webhook on loop.completed event and respects cooldown.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7899;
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

function initGitRepo(dir, name) {
  fs.mkdirSync(dir, { recursive: true });
  const env = {
    ...process.env,
    GIT_AUTHOR_NAME: "test",
    GIT_AUTHOR_EMAIL: "test@example.com",
    GIT_COMMITTER_NAME: "test",
    GIT_COMMITTER_EMAIL: "test@example.com",
  };
  execFileSync("git", ["init"], { cwd: dir, env, stdio: "pipe" });
  fs.writeFileSync(path.join(dir, "README.md"), `# ${name}\n`);
  execFileSync("git", ["add", "README.md"], { cwd: dir, env, stdio: "pipe" });
  execFileSync("git", ["commit", "-m", "init"], { cwd: dir, env, stdio: "pipe" });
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

function startEphemeralWebhookServer() {
  const received = [];
  const server = http.createServer((req, res) => {
    const chunks = [];
    req.on("data", (chunk) => chunks.push(chunk));
    req.on("end", () => {
      const body = Buffer.concat(chunks).toString("utf8");
      if (req.method === "POST") {
        received.push({
          method: req.method,
          url: req.url,
          headers: req.headers,
          body,
        });
      }
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ ok: true }));
    });
  });
  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      resolve({
        server,
        received,
        url: `http://127.0.0.1:${addr.port}/webhook`,
      });
    });
  });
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
  tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-loops-automations-e2e-"));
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
    },
    stdio: "pipe",
  });
  serverProc.stdout.on("data", () => {});
  serverProc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 15000);
});

test.afterAll(async () => {
  if (serverProc) serverProc.kill("SIGKILL");
  if (tmpDir) fs.rmSync(tmpDir, { recursive: true, force: true });
});

test("bounded loop verify-until-green runs from thread UI and completes cleanly", async ({
  page,
}) => {
  const errors = attachErrorListeners(page);

  const repoDir = path.join(tmpDir, "repo-loop-ui");
  initGitRepo(repoDir, "repo-loop-ui");

  const projectRes = await apiJson("POST", "/api/v1/projects", { path: repoDir });
  expect(projectRes.status).toBeLessThan(300);
  const project = projectRes.json;

  const threadRes = await apiJson(
    "POST",
    `/api/v1/projects/${project.id}/threads`,
    { title: "Verify Loop Thread" }
  );
  expect(threadRes.status).toBeLessThan(300);
  const thread = threadRes.json;

  await page.goto(`${BASE}/#thread/${thread.id}`);
  // Loops now lives inside the header's More ▾ menu.
  await page.locator("[data-more-toggle]").click();
  await expect(page.locator("[data-loops-toggle]")).toBeVisible();
  await expect(page.locator("[data-loops-bar]")).toBeHidden();
  await page.locator("[data-loops-toggle]").click();
  await expect(page.locator("[data-loops-bar]")).toBeVisible();

  await page.locator("[data-loop-start-toggle]").click();
  await expect(page.locator("[data-loop-start-form]")).toBeVisible();

  await page.locator("[data-loop-kind]").selectOption("verify-until-green");
  await expect(page.locator("[data-loop-kind]")).toHaveValue("verify-until-green");
  await page.locator("[data-loop-goal]").fill("verify repo check");
  await page.locator("[data-loop-verify-cmd]").fill("true");
  await page.locator("[data-loop-max-iter]").fill("2");
  await page.locator("[data-loop-start-submit]").click();

  await expect(
    page.locator('[data-loop-status="completed"]').first()
  ).toBeVisible({ timeout: 15000 });

  const loopsRes = await apiJson(
    "GET",
    `/api/v1/threads/${thread.id}/loops?include_iterations=true`
  );
  expect(loopsRes.status).toBe(200);
  const loops = Array.isArray(loopsRes.json)
    ? loopsRes.json
    : (loopsRes.json && loopsRes.json.loops) || [];
  expect(loops.length).toBeGreaterThanOrEqual(1);
  const loop =
    loops.find((item) => item.goal === "verify repo check") || loops[0];
  expect(loop.status).toBe("completed");
  expect(Array.isArray(loop.iterations)).toBe(true);
  expect(loop.iterations).toHaveLength(1);
  expect(loop.iterations[0].passed).toBe(true);

  // Fold Loops bar again and verify header button preserves count.
  const openMoreMenu = async () => {
    const menu = page.locator("[data-more-menu]");
    if (!(await menu.isVisible())) {
      await page.locator("[data-more-toggle]").click();
      await expect(menu).toBeVisible();
    }
  };
  await openMoreMenu();
  await page.locator("[data-loops-toggle]").click();
  await expect(page.locator("[data-loops-bar]")).toBeHidden();
  await openMoreMenu();
  await expect(page.locator("[data-loops-toggle]")).toContainText("Loops (1)");

  // Start a long-running loop externally (same path as agent start_loop MCP tool)
  // while the Loops bar is folded: header button lights up live and reveals it on click.
  const agentLoopRes = await apiJson(
    "POST",
    `/api/v1/threads/${thread.id}/loops`,
    {
      kind: "verify-until-green",
      goal: "agent-initiated loop",
      verify_command: "sleep 15",
      max_iterations: 2,
    }
  );
  expect(agentLoopRes.status).toBeLessThan(300);
  const agentLoopId = agentLoopRes.json.id || (agentLoopRes.json.loop && agentLoopRes.json.loop.id);

  await openMoreMenu();
  const loopsToggle = page.locator("[data-loops-toggle]");
  await expect(loopsToggle).toHaveAttribute("data-loops-active", "true", { timeout: 10000 });
  await expect(loopsToggle.locator(".dot-live")).toBeVisible();
  await expect(loopsToggle).toContainText("Loops (2)");
  await expect(page.locator("[data-loops-bar]")).toBeHidden();

  await loopsToggle.click();
  await expect(page.locator("[data-loops-bar]")).toBeVisible();
  await expect(page.locator("[data-loops-bar]")).toContainText("agent-initiated loop");
  await page.locator(`[data-loop-cancel="${agentLoopId}"]`).click();
  await openMoreMenu();
  await expect(loopsToggle).toHaveAttribute("data-loops-active", "false", { timeout: 10000 });

  expect(errors).toEqual([]);
});

test("automation rules CRUD, toggle, dry-run test, and delete from Settings UI", async ({
  page,
}) => {
  const errors = attachErrorListeners(page);

  await page.goto(`${BASE}/#settings`);
  await expect(page.locator("[data-automations-section]")).toBeVisible();

  await page.locator("[data-automation-new-toggle]").click();
  await expect(page.locator("[data-automation-form]")).toBeVisible();

  await page.locator("[data-automation-name]").fill("Notify on failed loop");
  await page.locator("[data-automation-trigger]").selectOption("loop.failed");
  await page.locator("[data-automation-action]").selectOption("enqueue_message");
  await page
    .locator("[data-automation-prompt]")
    .fill("Investigate failure in {{thread_id}}");
  await page.locator("[data-automation-submit]").click();

  const row = page
    .locator("[data-automation-list] [data-automation-row]")
    .filter({ hasText: "Notify on failed loop" });
  await expect(row).toBeVisible();
  const ruleId = await row.getAttribute("data-automation-row");
  expect(ruleId).toBeTruthy();

  const toggle = page.locator(`[data-automation-toggle="${ruleId}"]`);
  await expect(toggle).toHaveAttribute("aria-checked", "true");
  await toggle.click();
  await expect(toggle).toHaveAttribute("aria-checked", "false");

  await page.reload();
  await expect(page.locator("[data-automations-section]")).toBeVisible();
  await expect(
    page.locator(`[data-automation-toggle="${ruleId}"]`)
  ).toHaveAttribute("aria-checked", "false");

  const [testRes] = await Promise.all([
    page.waitForResponse(
      (res) =>
        res.url().includes(`/api/v1/automations/${ruleId}/test`) &&
        res.request().method() === "POST"
    ),
    page.locator(`[data-automation-test="${ruleId}"]`).click(),
  ]);
  expect(testRes.ok()).toBe(true);
  await expect(page.locator("[data-automations-section]")).toBeVisible();
  await expect(page.locator("[data-automations-section] [data-automation-error], [data-automations-section] .banner")).toHaveCount(0);

  await page.locator(`[data-automation-delete="${ruleId}"]`).click();
  await expect(
    page.locator(`[data-automation-row="${ruleId}"]`)
  ).toHaveCount(0);

  expect(errors).toEqual([]);
});

test("live automation triggers webhook on loop.completed event and respects cooldown", async ({
  page,
}) => {
  const errors = attachErrorListeners(page);

  const repoDir = path.join(tmpDir, "repo-webhook");
  initGitRepo(repoDir, "repo-webhook");

  const projectRes = await apiJson("POST", "/api/v1/projects", { path: repoDir });
  expect(projectRes.status).toBeLessThan(300);
  const project = projectRes.json;

  const threadRes = await apiJson(
    "POST",
    `/api/v1/projects/${project.id}/threads`,
    { title: "Webhook Automation Thread" }
  );
  expect(threadRes.status).toBeLessThan(300);
  const thread = threadRes.json;

  const webhook = await startEphemeralWebhookServer();
  let ruleId = null;

  try {
    const ruleRes = await apiJson("POST", "/api/v1/automations", {
      name: "Webhook on loop completed",
      enabled: true,
      trigger_event: "loop.completed",
      action_kind: "webhook_notify",
      action_config: { url: webhook.url },
      cooldown_seconds: 30,
    });
    expect(ruleRes.status).toBeLessThan(300);
    ruleId = ruleRes.json && ruleRes.json.id;
    expect(ruleId).toBeTruthy();

    const loop1Res = await apiJson(
      "POST",
      `/api/v1/threads/${thread.id}/loops`,
      {
        kind: "verify-until-green",
        goal: "webhook loop 1",
        verify_command: "true",
        max_iterations: 2,
      }
    );
    expect(loop1Res.status).toBeLessThan(300);
    const loop1 = loop1Res.json;

    await expect
      .poll(() => webhook.received.length, {
        timeout: 10000,
        intervals: [100, 200, 500],
      })
      .toBe(1);

    const delivery = webhook.received[0];
    expect(delivery.headers["x-workbench-event"]).toBe("loop.completed");
    expect(delivery.headers["x-workbench-rule-id"]).toBe(ruleId);
    const payload = JSON.parse(delivery.body);
    expect(
      payload.thread_id === thread.id ||
        JSON.stringify(payload).includes(thread.id)
    ).toBe(true);

    if (loop1 && loop1.id) {
      await expect
        .poll(
          async () => {
            const res = await apiJson("GET", `/api/v1/loops/${loop1.id}`);
            return res.json && (res.json.loop ? res.json.loop.status : res.json.status);
          },
          { timeout: 10000, intervals: [100, 250] }
        )
        .toBe("completed");
    }

    const loop2Res = await apiJson(
      "POST",
      `/api/v1/threads/${thread.id}/loops`,
      {
        kind: "verify-until-green",
        goal: "webhook loop 2 cooldown",
        verify_command: "true",
        max_iterations: 2,
      }
    );
    expect(loop2Res.status).toBeLessThan(300);
    const loop2 = loop2Res.json;

    if (loop2 && loop2.id) {
      await expect
        .poll(
          async () => {
            const res = await apiJson("GET", `/api/v1/loops/${loop2.id}`);
            return res.json && (res.json.loop ? res.json.loop.status : res.json.status);
          },
          { timeout: 10000, intervals: [100, 250] }
        )
        .toBe("completed");
    }

    await new Promise((r) => setTimeout(r, 500));
    expect(webhook.received).toHaveLength(1);
  } finally {
    if (ruleId) {
      await apiJson("DELETE", `/api/v1/automations/${ruleId}`).catch(() => {});
    }
    await new Promise((resolve) => webhook.server.close(resolve));
  }

  expect(errors).toEqual([]);
});

test("webhook_notify form shows clear autonomous consent disclosure and requires 1-click allow", async ({
  page,
}) => {
  const errors = attachErrorListeners(page);

  await page.goto(`${BASE}/#settings`);
  await expect(page.locator("[data-automations-section]")).toBeVisible();

  await page.locator("[data-automation-new-toggle]").click();
  await expect(page.locator("[data-automation-form]")).toBeVisible();

  await page.locator("[data-automation-name]").fill("Webhook consent check");
  await page.locator("[data-automation-trigger]").selectOption("loop.completed");
  await page.locator("[data-automation-action]").selectOption("webhook_notify");
  await page
    .locator("[data-automation-webhook-url]")
    .fill("https://hooks.example.internal/workbench");

  const disclosure = page.locator("[data-automation-webhook-disclosure]");
  await expect(disclosure).toBeVisible();
  await expect(disclosure).toContainText("hooks.example.internal");
  await expect(disclosure).toContainText("loop.completed");
  await expect(disclosure).toContainText("redirects disabled");

  // Submitting before checking allow should surface a clear error without creating the rule.
  await page.locator("[data-automation-submit]").click();
  await expect(page.locator("[data-automation-error]")).toContainText(
    "Confirm autonomous outbound webhook delivery"
  );

  // One click to allow creates the rule and displays the audit summary on the rule card.
  await page.locator("[data-automation-webhook-allow]").check();
  await page.locator("[data-automation-submit]").click();

  const row = page
    .locator("[data-automation-list] [data-automation-row]")
    .filter({ hasText: "Webhook consent check" });
  await expect(row).toBeVisible();
  const ruleId = await row.getAttribute("data-automation-row");
  expect(ruleId).toBeTruthy();

  await expect(
    page.locator(`[data-automation-webhook-summary="${ruleId}"]`)
  ).toContainText("https://hooks.example.internal/workbench");

  await page.locator(`[data-automation-delete="${ruleId}"]`).click();
  await expect(
    page.locator(`[data-automation-row="${ruleId}"]`)
  ).toHaveCount(0);

  expect(errors).toEqual([]);
});
