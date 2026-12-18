// Task 9.8 chromium DOM pass: the activity pane — now the single right-hand
// drawer, the Custom Bar (the ActivitySidebar is retired; its capabilities
// live in Custom Bar widgets).
//
// Real server, real git, a scripted stub model, and a TLS stub FORGE (a
// Gitea-shaped API answering Reachable + the open-PR listing + the
// link-time PR lookup; the server trusts its certificate through
// SSL_CERT_FILE, exactly how the production client verifies any forge).
// The built web/ shell in headless chromium asserts the states as DOM STATE:
//
//   - the drawer opens on the RIGHT (the rail is on its left default);
//   - a running tool appears in the conversation (the live turn's tool line);
//   - a linked Gitea PR shows in Open PRs & CI with author + state;
//   - a local project explains the clean empty (never an unexplained empty);
//   - a failed watch poll is loud (the forge's own words), not a silent
//     empty - proven by watching the linked PR, killing the forge stub, and
//     letting the server's 1s poll tick fail against the dead forge.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const https = require("https");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7871;
const MODEL_PORT = 7872;
const FORGE_PORT = 7873;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;
const MODEL_URL = `http://127.0.0.1:${MODEL_PORT}/v1/chat/completions`;
const REPO_URL = `https://localhost:${FORGE_PORT}/kit/demo`;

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

function waitForPort(port, timeoutMs, host = "127.0.0.1") {
  const deadline = Date.now() + timeoutMs;
  return new Promise((resolve, reject) => {
    const tryOnce = () => {
      const sock = net.connect(port, host);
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

// Scripted stub model (the shell spec's shape): chat call 1 -> write tool
// call; call 2+ -> done content, as OpenAI SSE because the workbench
// streams tool rounds. The /models probe (GET) answers without advancing
// the script.
function writeSSE(res, chunk) {
  res.writeHead(200, {
    "content-type": "text/event-stream",
    "cache-control": "no-cache",
  });
  res.end(`data: ${JSON.stringify(chunk)}\n\ndata: [DONE]\n\n`);
}

function startStubModel() {
  const calls = [];
  const server = http.createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      if (req.method !== "POST") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ data: [{ id: "qwen" }] }));
        return;
      }
      calls.push(JSON.parse(body || "{}"));
      if (calls.length === 1) {
        writeSSE(res, {
          choices: [
            {
              delta: {
                tool_calls: [
                  {
                    index: 0,
                    id: "call_1",
                    type: "function",
                    function: {
                      name: "write",
                      arguments: JSON.stringify({
                        path: "notes/hello.txt",
                        content: "activity pane proof\n",
                      }),
                    },
                  },
                ],
              },
            },
          ],
        });
        return;
      }
      // Hold the closing content so the live tool line stays up. The activity
      // pane reads that live turn, and a finished turn retires out of it.
      setTimeout(
        () =>
          writeSSE(res, {
            choices: [{ delta: { content: "Done." } }],
          }),
        2000,
      );
    });
  });
  return new Promise((resolve) => {
    server.listen(MODEL_PORT, "127.0.0.1", () => resolve({ server, calls }));
  });
}

// A self-signed TLS cert for localhost (SAN) — the server's forge client
// trusts it via SSL_CERT_FILE, so the production verification path is
// exercised, not bypassed.
function makeForgeCert(dir) {
  const key = path.join(dir, "forge.key");
  const cert = path.join(dir, "forge.pem");
  execFileSync(
    "openssl",
    [
      "req", "-x509", "-newkey", "rsa:2048", "-nodes",
      "-keyout", key, "-out", cert, "-days", "2",
      "-subj", "/CN=localhost",
      "-addext", "subjectAltName=DNS:localhost,IP:127.0.0.1",
    ],
    { stdio: "ignore" },
  );
  return { key, cert };
}

let forgeAlive = true;
function startForgeStub(key, cert) {
  const server = https.createServer(
    { key: fs.readFileSync(key), cert: fs.readFileSync(cert) },
    (req, res) => {
      if (!forgeAlive) {
        res.destroy(); // connection reset: the loud-failure case, fast
        return;
      }
      if (req.url === "/api/v1/repos/kit/demo") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ full_name: "kit/demo" })); // Reachable: public
        return;
      }
      // Link-time PR lookup (GET /repos/kit/demo/pulls/4 + the combined
      // commit status of its head SHA), the shape the server's
      // GetPullSnapshot exercises.
      if (req.url === "/api/v1/repos/kit/demo/pulls/4") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(
          JSON.stringify({
            number: 4,
            title: "Activity sidebar",
            state: "open",
            merged: false,
            mergeable: true,
            html_url: REPO_URL + "/pulls/4",
            comments: 0,
            user: { login: "kit" },
            head: { ref: "feat/custom-bar", sha: "deadbeef" },
            base: { ref: "main" },
          }),
        );
        return;
      }
      if (req.url === "/api/v1/repos/kit/demo/commits/deadbeef/status") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(
          JSON.stringify({ state: "success", total_count: 0, statuses: [] }),
        );
        return;
      }
      // Everything else (issue/review listings, user probe) answers empty or
      // 404 like the real list endpoints do.
      res.writeHead(404).end();
    },
  );
  return new Promise((resolve) => {
    server.listen(FORGE_PORT, "127.0.0.1", () => resolve(server));
  });
}

async function startServer(go, caFile) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-act-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-act-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_INFERENCE_URL: MODEL_URL,
    HIRDFORGE_WORKBENCH_INFERENCE_API_KEY: "test-key",
    HIRDFORGE_WORKBENCH_GITEA_TOKEN: "forge-test-token",
    // The token is a credential for one forge; the server refuses to start
    // with a token and no host to bind it to.
    HIRDFORGE_WORKBENCH_GITEA_HOST: `localhost:${FORGE_PORT}`,
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
    SSL_CERT_FILE: caFile, // the Go x509 system pool honors this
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

let model, server, forge, localRepoDir;
const consoleErrors = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  localRepoDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-act-repo-"));
  git(localRepoDir, "init");
  fs.writeFileSync(path.join(localRepoDir, "README.md"), "fixture\n");
  git(localRepoDir, "add", "-A");
  git(localRepoDir, "-c", "user.email=f@example", "-c", "user.name=f", "commit", "-m", "f");

  const certDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-act-cert-"));
  const { key, cert } = makeForgeCert(certDir);
  forge = await startForgeStub(key, cert);
  model = await startStubModel();
  server = await startServer(go, cert);
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
  if (model) model.server.close();
  if (forge) forge.close();
});

test("the activity pane: running tool, PRs with a token, explained empties, loud failures", async ({
  page,
}) => {
  page.on("pageerror", (err) => consoleErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error" && !/409|502|Failed to load resource/.test(msg.text())) {
      consoleErrors.push(msg.text());
    }
  });

  // A local project with a thread (for the running-tool assertion) and a
  // Gitea-backed project (for the PR listing).
  const proj = await post("/api/v1/projects", { path: localRepoDir });
  const th = await post(`/api/v1/projects/${proj.id}/threads`, { title: "activity proof" });
  const scmProj = await post("/api/v1/projects", { repo_url: REPO_URL });

  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th.id}"]`).click();
  // The single right-hand drawer is the Custom Bar (the ActivitySidebar is
  // retired): open it with its edge pull-tab.
  await page.locator("[data-right-rail-toggle]").first().click();
  const bar = page.locator("[data-right-rail]");
  await expect(bar).toBeVisible();
  await expect(bar).toHaveAttribute("aria-label", "Custom Bar");
  await expect(bar.locator("[data-right-rail-title]")).toHaveText("Custom Bar");

  // A running tool is visible in the composer while unmanaged (the write runs).
  await page.locator("[data-mode-select]").click();
  await page.locator("[data-mode-option='unmanaged']").click();
  await expect(page.locator("[data-mode-select]")).toHaveAttribute(
    "data-value",
    "unmanaged",
  );
  await page.locator("[data-composer-input]").fill("write notes/hello.txt");
  await page.locator("[data-send-btn]").click();
  // data-tool-line carries the server call_id ("c1"), never the tool name;
  // the tool name rides on .tool-name inside the line (as on main).
  await expect(page.locator("[data-tool-line]")).toContainText("write", {
    timeout: 30000,
  });

  // The Open PRs & CI widget on the LOCAL project explains the clean empty
  // (never an unexplained empty).
  const pulls = bar.locator("[data-rail-widget='prs']");
  await expect(pulls.locator("[data-rr-pr-empty], .rr-empty")).toContainText(
    "No open watched PRs",
    { timeout: 15000 },
  );

  // Link a PR on the thread: the Custom Bar header owns the link form, and
  // the linked PR appears in the Open PRs & CI widget with author + state.
  // The row is keyed by the store's pr_<seq>_<hex8> link id (the forge's
  // number rides as #4 in the row, not in the attribute).
  await page.locator("[data-right-rail-link-pr]").click();
  await page
    .locator("[data-pr-link-input]")
    .fill(REPO_URL + "/pulls/4");
  await page.locator("[data-pr-link-form] button[type='submit']").click();
  const pullRow = bar.locator(".rr-pr-row").filter({ hasText: "#4" });
  await expect(pullRow).toBeVisible({ timeout: 15000 });
  await expect(pullRow).toContainText("Activity sidebar");
  await expect(pullRow).toContainText("kit");
  await expect(pullRow.locator("[data-pull-state='open']")).toBeVisible();

  // A failed poll is loud: watch the PR (the server starts polling on its
  // 1s tick), then kill the forge; the next poll hits the dead stub and its
  // words surface in the widget - never a silent empty.
  const pullsRes = await fetch(`${BASE}/api/v1/threads/${th.id}/pulls`);
  const pullsBody = await pullsRes.json();
  const prId = pullsBody.pulls[0].id;
  await fetch(`${BASE}/api/v1/threads/${th.id}/pulls/${prId}/watch`, {
    method: "POST",
  });
  //   first watch poll lands 30s after the watch (the watch-time baseline
  //   snapshot just refreshed), so the window must span that interval.
  forgeAlive = false;
  await expect(
    bar.locator(".rr-poll-error").filter({ hasText: "poll failed" }).first(),
  ).toBeVisible({ timeout: 45000 });
  await expect(
    bar.locator(".rr-poll-error-msg").first(),
  ).toContainText(/reset|connect|EOF|refused/i);

  // The bar never touches anything writable: no merge, push, or comment
  // affordance at all.
  await expect(
    bar.locator('button:has-text("merge"), button:has-text("push"), button:has-text("comment")')
  ).toHaveCount(0);

  expect(consoleErrors).toEqual([]);
});
