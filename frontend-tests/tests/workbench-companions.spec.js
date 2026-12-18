// Linked companion repositories E2E spec:
// 1. Attach a companion git repo (infra-deploy) from the thread header's Repos
//    bar with "link to project (new threads)" enabled.
// 2. Verify the companion chip renders with its per-thread worktree on disk,
//    toggles rw -> ro live, and automatically materializes an isolated second
//    companion worktree for a newly created thread on the same project.
// 3. Detach from the first thread and verify cleanup + zero console errors.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
// 7895/7896 clash with workbench-host-exec.spec.js; this pair is free across
// all 20 specs (verified: no other spec binds 79xx >= 7911), so the files can
// run concurrently on separate Playwright workers.
const SERVER_PORT = 7911;
const MODEL_PORT = 7912;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;
const MODEL_URL = `http://127.0.0.1:${MODEL_PORT}/v1/chat/completions`;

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
    } catch (_) {}
  }
  test.fail(true, "no go toolchain found");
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

function startStubModel() {
  const server = http.createServer((req, res) => {
    res.writeHead(200, { "content-type": "application/json" });
    res.end(JSON.stringify({ data: [{ id: "qwen" }] }));
  });
  return new Promise((resolve) => server.listen(MODEL_PORT, "127.0.0.1", () => resolve(server)));
}

let modelServer;
let serverProc;
let tmpDir;
let obaRepo;
let deployRepo;

test.beforeAll(async () => {
  tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-companions-e2e-"));
  const dataDir = path.join(tmpDir, "data");
  obaRepo = path.join(tmpDir, "oba");
  deployRepo = path.join(tmpDir, "infra-deploy");
  initGitRepo(obaRepo, "oba");
  initGitRepo(deployRepo, "infra-deploy");

  modelServer = await startStubModel();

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
      HIRDFORGE_WORKBENCH_INFERENCE_URL: MODEL_URL,
      HIRDFORGE_WORKBENCH_INFERENCE_API_KEY: "test-key",
      HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
    },
    stdio: "pipe",
  });
  await waitForPort(SERVER_PORT, 15000);
});

test.afterAll(async () => {
  if (serverProc && serverProc.exitCode === null) {
    const exited = new Promise((r) => serverProc.once("exit", r));
    serverProc.kill("SIGTERM");
    await Promise.race([exited, new Promise((r) => setTimeout(r, 3000))]);
    if (serverProc.exitCode === null) serverProc.kill("SIGKILL");
  }
  if (modelServer) await new Promise((r) => modelServer.close(r));
  if (tmpDir) fs.rmSync(tmpDir, { recursive: true, force: true });
});

async function apiJson(method, urlPath, body) {
  const res = await fetch(`${BASE}${urlPath}`, {
    method,
    headers: body ? { "content-type": "application/json" } : {},
    body: body ? JSON.stringify(body) : undefined,
  });
  const text = await res.text();
  return { status: res.status, json: text ? JSON.parse(text) : null };
}

async function openMoreMenu(page) {
  const menu = page.locator("[data-more-menu]");
  if (!(await menu.isVisible())) {
    await page.locator("[data-more-toggle]").click();
    await expect(menu).toBeVisible();
  }
}

test("linked companion repos: attach, toggle rw/ro, inherit on new thread, detach", async ({ page }) => {
  const errors = [];
  page.on("pageerror", (e) => errors.push(`pageerror: ${e.message}`));
  page.on("console", (msg) => {
    if (msg.type() === "error") errors.push(`console.error: ${msg.text()}`);
  });

  // Seed two git projects and a thread in oba.
  const oba = (await apiJson("POST", "/api/v1/projects", { path: obaRepo })).json;
  const deploy = (await apiJson("POST", "/api/v1/projects", { path: deployRepo })).json;
  const th1 = (await apiJson("POST", `/api/v1/projects/${oba.id}/threads`, { title: "Enable SSO" })).json;

  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th1.id}"]`).click();
  // Repos now lives inside the header's More ▾ menu.
  await page.locator("[data-more-toggle]").click();
  await expect(page.locator("[data-companions-toggle]")).toBeVisible();
  await expect(page.locator("[data-thread-companions-bar]")).toBeHidden();

  // Open Repos bar and attach infra-deploy (default rw + linked to oba).
  await page.locator("[data-companions-toggle]").click();
  await expect(page.locator("[data-companion-manage]")).toBeVisible();
  await page.locator("[data-companion-select]").selectOption(deploy.id);
  await page.locator("[data-companion-attach-submit]").click();

  // Companion chip appears with rw access and Repos (1) badge.
  const chip = page.locator(`[data-thread-companion="${deploy.id}"]`);
  await expect(chip).toBeVisible();
  await expect(chip).toContainText("infra-deploy");
  await expect(page.locator(`[data-companion-toggle-access="${deploy.id}"]`)).toHaveText("rw");
  await openMoreMenu(page);
  await expect(page.locator("[data-companions-toggle]")).toContainText("Repos (1)");

  // Verify the dedicated per-thread companion worktree exists on disk.
  const comps1 = (await apiJson("GET", `/api/v1/threads/${th1.id}/companions`)).json;
  expect(comps1).toHaveLength(1);
  expect(fs.existsSync(comps1[0].worktree_path)).toBe(true);

  // Folding via header Repos button hides the REPOS strip even while repos are attached.
  await openMoreMenu(page);
  await page.locator("[data-companions-toggle]").click();
  await expect(page.locator("[data-thread-companions-bar]")).toBeHidden();
  await openMoreMenu(page);
  await expect(page.locator("[data-companions-toggle]")).toContainText("Repos (1)");
  await page.locator("[data-companions-toggle]").click();
  await expect(page.locator("[data-thread-companions-bar]")).toBeVisible();
  await expect(chip).toBeVisible();

  // Toggle access rw -> ro right on the chip.
  await page.locator(`[data-companion-toggle-access="${deploy.id}"]`).click();
  await expect(page.locator(`[data-companion-toggle-access="${deploy.id}"]`)).toHaveText("ro");

  // Create a second thread in oba -> inherits infra-deploy with its own distinct worktree!
  const th2 = (await apiJson("POST", `/api/v1/projects/${oba.id}/threads`, { title: "Second thread" })).json;
  expect(th2.companions).toHaveLength(1);
  expect(th2.companions[0].worktree_path).not.toBe(comps1[0].worktree_path);
  expect(fs.existsSync(th2.companions[0].worktree_path)).toBe(true);

  // Detach from thread 1 via chip button -> chip disappears and worktree removed.
  await page.locator(`[data-companion-detach="${deploy.id}"]`).click();
  await expect(chip).toBeHidden();
  expect(fs.existsSync(comps1[0].worktree_path)).toBe(false);

  expect(errors).toEqual([]);
});
