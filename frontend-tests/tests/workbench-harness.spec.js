// H2 DOM pass: an ACP turn against a stub agent. The built shell, a live
// server, and a newline-JSON fake harness. Covers the picker, the sandbox
// gate on access, the folded thought, the plan, the unrouted chip, and
// the harness line on the turn — including after a reload.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7893;
const MODEL_PORT = 7894;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;
const MODEL_URL = `http://127.0.0.1:${MODEL_PORT}/v1/chat/completions`;
const AGENT = path.join(REPO, "frontend-tests", "fake-acp-agent.js");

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

function git(cwd, ...args) {
  execFileSync("git", args, { cwd, stdio: "pipe" });
}

function startStubModel() {
  const server = http.createServer((req, res) => {
    res.writeHead(200, { "content-type": "application/json" });
    res.end(JSON.stringify({ data: [{ id: "qwen" }] }));
  });
  return new Promise((resolve) => {
    server.listen(MODEL_PORT, "127.0.0.1", () => resolve(server));
  });
}

async function startServer(go) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-harness-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-harness-data-"));
  const manifestDir = path.join(dataDir, "harnesses");
  fs.mkdirSync(manifestDir, { recursive: true });
  // Override the builtin OpenCode manifest too, so the probe never spawns
  // the real binary. Both ids run the same stub agent.
  for (const id of ["fake", "opencode"]) {
    const manifest = {
      id,
      name: id === "fake" ? "Fake" : "Opencode",
      driver: "acp",
      command: process.execPath,
      args: [AGENT],
    };
    fs.writeFileSync(path.join(manifestDir, `${id}.json`), JSON.stringify(manifest));
  }
  const env = { ...process.env };
  delete env.HIRDFORGE_WORKBENCH_TOKEN;
  env.HIRDFORGE_WORKBENCH_HOST = "127.0.0.1";
  env.HIRDFORGE_WORKBENCH_PORT = String(SERVER_PORT);
  env.HIRDFORGE_WORKBENCH_MODELS = "qwen";
  env.HIRDFORGE_WORKBENCH_MODEL = "qwen";
  env.HIRDFORGE_WORKBENCH_INFERENCE_URL = MODEL_URL;
  env.HIRDFORGE_WORKBENCH_DATA_DIR = dataDir;
  const proc = spawn(serverBin, [], { env, stdio: "pipe" });
  proc.stdout.on("data", () => {});
  proc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 15000);
  return { proc };
}

async function api(method, pathname, payload) {
  const res = await fetch(`${BASE}${pathname}`, {
    method,
    headers: { "content-type": "application/json" },
    body: payload === undefined ? undefined : JSON.stringify(payload),
  });
  if (res.status >= 300) {
    throw new Error(`${method} ${pathname} -> ${res.status}: ${await res.text()}`);
  }
  return res.status === 204 ? null : res.json();
}

// A guarantee is measured over finished turns, so it appears when the turn
// settles, not when its first tool line streams. Poll the API, then read the
// DOM: the badge is late for a real reason, and never late for a fake one.
async function waitHarnessBadge(id, expected, timeoutMs = 20000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const info = (await api("GET", "/api/v1/harnesses")).find((h) => h.id === id);
    if (info && info.guarantee === expected) return info;
    if (Date.now() > deadline) {
      throw new Error(`harness ${id} guarantee = ${info && info.guarantee}, want ${expected}`);
    }
    await new Promise((r) => setTimeout(r, 250));
  }
}

let model, server, proj;
const errors = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  const repoDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-harness-repo-"));
  git(repoDir, "init");
  fs.writeFileSync(path.join(repoDir, "README.md"), "fixture\n");
  git(repoDir, "add", "-A");
  git(repoDir, "-c", "user.email=f@e", "-c", "user.name=f", "commit", "-m", "fixture");
  model = await startStubModel();
  server = await startServer(go);
  proj = await api("POST", "/api/v1/projects", { path: repoDir });
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
  if (model) model.close();
});

test.beforeEach(async ({ page }) => {
  errors.length = 0;
  page.on("pageerror", (err) => errors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") errors.push(msg.text());
  });
});

test("settings lists each harness with its probe and sandbox state", async ({ page }) => {
  await page.goto(`${BASE}/#settings`);
  const listed = await api("GET", "/api/v1/harnesses");
  const fakeInfo = listed.find((h) => h.id === "fake");
  const fake = page.locator('[data-harness-row="fake"]');
  await expect(fake).toBeVisible({ timeout: 20000 });
  await expect(fake.locator("[data-harness-status]")).toHaveAttribute("data-harness-status", "ready");
  await expect(fake.locator("[data-harness-version]")).toHaveText("1.2.3");
  await expect(fake.locator("[data-harness-sandbox]")).toContainText(
    fakeInfo.sandbox === "active" ? "Sandboxed" : "Unmanaged only",
  );
  await expect(fake.locator("[data-harness-capabilities]")).toContainText("resume");

  const native = page.locator('[data-harness-row="native"]');
  await expect(native.locator("[data-harness-sandbox]")).toContainText("In-process");
  await expect(native.locator("[data-harness-status]")).toHaveAttribute("data-harness-status", "ready");

  // H4: the guarantee the harness earned, straight from the API. A chip only
  // where the API has the field, and the word in it is the API's word.
  for (const id of ["native", "fake"]) {
    const info = listed.find((h) => h.id === id);
    const chip = page.locator(`[data-harness-row="${id}"] [data-harness-guarantee]`);
    if (!info.guarantee) {
      await expect(chip).toHaveCount(0);
      continue;
    }
    await expect(chip).toHaveText(info.guarantee);
  }
  // The in-process loop needs no evidence to earn it: every effect it makes is
  // Workbench's own, behind Workbench's own policy.
  expect(listed.find((h) => h.id === "native").guarantee).toBe("routed");
  expect(errors).toEqual([]);
});

test("a lane probe error shows only where lanes are used, and retries in place", async ({ page }) => {
  const th = await api("POST", `/api/v1/projects/${proj.id}/threads`, { title: "probe error" });

  // Every endpoint reports a failed probe, as after a boot where the model
  // gateway came up later than the server.
  const probeError = 'Get "http://127.0.0.1:1/v1/models": connection refused';
  await page.route("**/api/v1/endpoints", async (route) => {
    if (route.request().method() !== "GET") return route.continue();
    const res = await route.fetch();
    const list = await res.json();
    for (const ep of list) ep.probe_error = probeError;
    await route.fulfill({ response: res, json: list });
  });
  let refreshes = 0;
  await page.route("**/api/v1/endpoints/*/models", async (route) => {
    refreshes += 1;
    await route.continue();
  });

  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th.id}"]`).click();

  // The in-process loop talks to the endpoint: the error is shown, with a retry.
  const banner = page.locator("[data-lane-probe-error]");
  await expect(banner).toContainText("connection refused");
  await banner.locator("[data-lane-probe-retry]").click();
  await expect.poll(() => refreshes).toBe(1);

  // A plugin harness that brings its own models does not: the error is noise there.
  await page.locator("[data-composer-settings-toggle]").click();
  await expect(page.locator("[data-composer-settings-popover]")).toBeVisible();
  await page.locator("[data-harness-select]").selectOption("fake");
  await page.keyboard.press("Escape");
  await expect(banner).toHaveCount(0);
});

test("a turn that acted without asking puts `reported` on the harness", async ({ page }) => {
  const th = await api("POST", `/api/v1/projects/${proj.id}/threads`, { title: "reported" });
  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th.id}"]`).click();
  await page.locator("[data-composer-settings-toggle]").click();
  await expect(page.locator("[data-composer-settings-popover]")).toBeVisible();
  await page.locator("[data-harness-select]").selectOption("fake");
  await expect(page.locator("[data-harness-select]")).toHaveValue("fake");
  await page.keyboard.press("Escape");
  await page.locator("[data-composer-input]").fill("hello badge");
  await page.locator("[data-send-btn]").click();
  const turn = page.locator("[data-turn]");
  await expect(turn.locator('[data-turn-state="finished"]')).toBeVisible({ timeout: 30000 });
  // Completed turns fold tool calls to one summary line by default (Wave
  // 2A); open the fold before checking the unrouted chip.
  await turn.locator("[data-tools-toggle]").click();
  await expect(turn.locator("[data-unrouted-chip]")).toBeVisible();
  const info = await waitHarnessBadge("fake", "reported");
  expect(info.guarantee).toBe("reported");

  await page.goto(`${BASE}/#settings`);
  const chip = page.locator('[data-harness-row="fake"] [data-harness-guarantee]');
  await expect(chip).toHaveText("reported", { timeout: 20000 });
  expect(errors).toEqual([]);
});

test("an ACP turn shows the plan, the folded thought, and the unrouted chip", async ({ page }) => {
  const th = await api("POST", `/api/v1/projects/${proj.id}/threads`, { title: "on fake" });
  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th.id}"]`).click();

  await page.locator("[data-composer-settings-toggle]").click();
  await expect(page.locator("[data-composer-settings-popover]")).toBeVisible();
  const harness = page.locator("[data-harness-select]");
  await expect(harness).toBeVisible({ timeout: 20000 });
  await harness.selectOption("fake");
  await expect(harness).toHaveValue("fake");
  await page.keyboard.press("Escape");

  // The model word lists the harness's own catalog, not only the endpoint lanes.
  const modelWord = page.locator("[data-model-select]");
  await modelWord.click();
  const pickle = page.locator("[data-lane-option='opencode/big-pickle']");
  await expect(pickle).toBeVisible({ timeout: 20000 });
  await expect(page.locator("[data-lane-option='opencode-go/kimi-k3']")).toBeVisible();
  await pickle.click();
  await expect(modelWord).toHaveText("Big Pickle");

  // Standard follows the kernel. Without Landlock it stays off.
  const listed = await api("GET", "/api/v1/harnesses");
  const fakeInfo = listed.find((h) => h.id === "fake");
  await page.locator("[data-mode-select]").click();
  const standard = page.locator("[data-mode-option='standard']");
  if (fakeInfo.sandbox === "active") {
    await expect(standard).toBeEnabled();
    await standard.click();
    await expect(page.locator("[data-mode-select]")).toHaveText("standard");
  } else {
    await expect(standard).toBeDisabled();
    await expect(standard).toContainText("needs the sandbox");
    await page.keyboard.press("Escape");
  }

  await page.locator("[data-composer-input]").fill("hello from the bench");
  await page.locator("[data-send-btn]").click();

  const turn = page.locator("[data-turn]");
  await expect(turn.locator('[data-msg-role="assistant"]')).toContainText(
    "echo: hello from the bench",
    { timeout: 30000 },
  );
  await expect(turn.locator("[data-plan]")).toContainText("say it back");
  await expect(turn.locator('[data-plan-status="completed"]')).toBeVisible();
  // Completed turns fold tool calls to one summary line by default (Wave
  // 2A); open the fold to inspect the line's unrouted chip and target.
  await turn.locator("[data-tools-toggle]").click();
  await expect(turn.locator("[data-unrouted-chip]")).toBeVisible();
  await expect(turn.locator("[data-unrouted-chip]")).toContainText("unrouted");
  await expect(turn.locator(".tool-target")).toHaveText("notes/x.txt");

  // The thought is folded, and it is not part of the reply.
  await expect(turn.locator("[data-thought-text]")).toHaveCount(0);
  await expect(turn.locator('[data-msg-role="assistant"]')).not.toContainText("hmm");
  await turn.locator("[data-thought-toggle]").click();
  await expect(turn.locator("[data-thought-text]")).toContainText("hmm");

  await expect(turn.locator("[data-turn-harness]")).toContainText("Fake");
  await expect(turn.locator("[data-turn-harness]")).toContainText("1.2.3");
  // The default `standard` access mode is intentionally hidden from the turn
  // meta (noise); a non-default mode still shows.
  if (fakeInfo.sandbox === "active") {
    await expect(turn.locator("[title='access mode']")).toHaveCount(0);
  } else {
    await expect(turn.locator("[title='access mode']")).toHaveText("unmanaged");
  }

  // After the first turn the harness is fixed (inside Settings popover).
  await page.locator("[data-composer-settings-toggle]").click();
  await expect(page.locator("[data-composer-settings-popover]")).toBeVisible();
  await expect(page.locator("[data-harness-option='native']")).toBeDisabled();
  await expect(page.locator("[data-harness-option='native']")).toContainText("start a new thread");
  await page.keyboard.press("Escape");

  // A reload renders the same turn from the durable transcript.
  await page.reload();
  await page.locator(`[data-thread-row="${th.id}"]`).click();
  const again = page.locator("[data-turn]");
  await expect(again.locator('[data-msg-role="assistant"]')).toContainText("echo: hello from the bench");
  await expect(again.locator("[data-plan]")).toContainText("say it back");
  await again.locator("[data-tools-toggle]").click();
  await expect(again.locator("[data-unrouted-chip]")).toBeVisible();
  await again.locator("[data-thought-toggle]").click();
  await expect(again.locator("[data-thought-text]")).toContainText("hmm");
  await expect(again.locator("[data-turn-harness]")).toContainText("1.2.3");

  expect(errors).toEqual([]);
});
