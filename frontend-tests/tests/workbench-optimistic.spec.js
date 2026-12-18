// Phase 1 regression spec:
// 1. Optimistic Enter-to-feed: composer clears immediately and the user's
//    message appears in the feed *before* a slow POST /messages returns, then
//    reconciles cleanly into a single durable turn with zero duplicates.
// 2. Rollback & draft preservation: a failed POST /messages removes the
//    optimistic turn, shows the error banner, and restores the unsent prompt.
// 3. Long user messages auto-collapse (>600 chars / >8 lines) and expand on click.
// 4. Zero uncaught page errors or console errors.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7891;
const MODEL_PORT = 7892;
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

function writeSSE(res, chunk) {
  res.writeHead(200, {
    "content-type": "text/event-stream",
    "cache-control": "no-cache",
  });
  res.end(`data: ${JSON.stringify(chunk)}\n\ndata: [DONE]\n\n`);
}

function startStubModel() {
  let n = 0;
  const server = http.createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      if (req.method !== "POST") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ data: [{ id: "qwen" }] }));
        return;
      }
      n += 1;
      writeSSE(res, {
        choices: [{ delta: { content: `Ack #${n}` } }],
      });
    });
  });
  return new Promise((resolve) => {
    server.listen(MODEL_PORT, "127.0.0.1", () => resolve({ server }));
  });
}

async function startServer() {
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    const go = goBin();
    const binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-opt-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-opt-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_INFERENCE_URL: MODEL_URL,
    HIRDFORGE_WORKBENCH_INFERENCE_API_KEY: "test-key",
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
  };
  const proc = spawn(serverBin, [], { env, stdio: "pipe" });
  proc.stdout.on("data", () => {});
  proc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 15000);
  return { proc, dataDir };
}

async function post(pathname, payload) {
  const res = await fetch(`${BASE}${pathname}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(payload),
  });
  if (res.status >= 300) {
    throw new Error(`POST ${pathname} -> ${res.status}: ${await res.text()}`);
  }
  return res.status === 204 ? null : res.json();
}

let model, server, repoDir;

test.beforeAll(async () => {
  repoDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-opt-repo-"));
  git(repoDir, "init");
  fs.writeFileSync(path.join(repoDir, "README.md"), "fixture\n");
  git(repoDir, "add", "-A");
  git(
    repoDir,
    "-c", "user.email=fixture@example", "-c", "user.name=fixture",
    "commit", "-m", "fixture",
  );
  model = await startStubModel();
  server = await startServer();
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
  if (model) model.server.close();
});

test("optimistic send renders before POST resolves, rolls back on error, and collapses long user inputs", async ({ page }) => {
  const consoleErrors = [];
  page.on("pageerror", (err) => consoleErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });

  const proj = await post("/api/v1/projects", { path: repoDir });
  const th = await post(`/api/v1/projects/${proj.id}/threads`, { title: "optimistic" });

  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th.id}"]`).click();
  const input = page.locator("[data-composer-input]");
  await expect(input).toBeVisible();

  // 1. Hold POST /messages open with an explicit gate so we prove the UI
  //    renders the user message and clears the composer *before* the server
  //    ever responds.
  let releasePost;
  const postHeld = new Promise((resolve) => {
    releasePost = resolve;
  });
  let postIntercepted;
  const gotPost = new Promise((resolve) => {
    postIntercepted = resolve;
  });

  await page.route(`**/api/v1/threads/${th.id}/messages`, async (route) => {
    if (route.request().method() === "POST") {
      postIntercepted();
      await postHeld;
      await route.continue();
      return;
    }
    await route.continue();
  });

  await input.fill("Instant optimistic prompt");
  await input.press("Enter");

  // While POST is still paused, composer is already empty and the optimistic
  // turn is already rendered in the feed.
  await gotPost;
  await expect(input).toHaveValue("");
  const optTurn = page.locator('[data-turn-optimistic="true"]');
  await expect(optTurn).toHaveCount(1);
  await expect(optTurn.locator('[data-msg-role="user"]')).toContainText("Instant optimistic prompt");
  await expect(optTurn.locator("[data-turn-sending]")).toBeVisible();

  // Now release the POST and wait for the real response before unrouting.
  const postResp = page.waitForResponse(
    (r) => r.url().includes(`/api/v1/threads/${th.id}/messages`) && r.request().method() === "POST",
  );
  releasePost();
  await postResp;
  await page.unroute(`**/api/v1/threads/${th.id}/messages`);

  await expect(page.locator('[data-turn-optimistic="true"]')).toHaveCount(0, { timeout: 15000 });
  await expect(page.locator("[data-turn]")).toHaveCount(1);
  await expect(page.locator('[data-turn] [data-turn-state="finished"]')).toBeVisible({ timeout: 15000 });
  await expect(page.locator('[data-msg-role="user"]')).toHaveCount(1);
  await expect(page.locator('[data-msg-role="assistant"]')).toContainText("Ack #1");

  // 2. Rollback & draft preservation on send failure.
  await page.route(`**/api/v1/threads/${th.id}/messages`, async (route) => {
    if (route.request().method() === "POST") {
      await route.fulfill({
        status: 500,
        contentType: "application/json",
        body: JSON.stringify({ error: "simulated send failure" }),
      });
      return;
    }
    await route.continue();
  });

  await input.fill("Keep this draft safe");
  await input.press("Enter");

  await expect(page.locator(".banner")).toContainText("simulated send failure");
  await expect(input).toHaveValue("Keep this draft safe");
  await expect(page.locator('[data-turn-optimistic="true"]')).toHaveCount(0);
  await expect(page.locator("[data-turn]")).toHaveCount(1);

  await page.unroute(`**/api/v1/threads/${th.id}/messages`);

  // 3. Long user message auto-collapses and expands on toggle click.
  const longPrompt = Array.from(
    { length: 14 },
    (_, i) => `QA failure line ${i + 1}: assertion failed at module_${i}.ts:${i * 10 + 3} expected 200 got 500`,
  ).join("\n");
  await input.fill(longPrompt);
  await input.press("Enter");

  await expect(page.locator("[data-turn]")).toHaveCount(2, { timeout: 15000 });
  await expect(page.locator('[data-turn-state="finished"]')).toHaveCount(2, { timeout: 15000 });
  const collapsedWrap = page.locator('[data-user-msg-collapsed="true"]');
  await expect(collapsedWrap).toHaveCount(1);
  const toggleBtn = collapsedWrap.locator("[data-user-msg-toggle]");
  await expect(toggleBtn).toContainText("Show full message");
  await toggleBtn.click();
  await expect(page.locator('[data-user-msg-collapsed="false"]')).toHaveCount(1);
  await expect(page.locator("[data-user-msg-toggle]")).toContainText("Collapse message");

  // 4. Filter out the intentional 500 network resource error from test step 2;
  //    there must be zero unexpected console/page errors.
  const unexpected = consoleErrors.filter(
    (msg) => !msg.includes("status of 500") && !msg.includes("simulated send failure"),
  );
  expect(unexpected).toEqual([]);
});
