// D56 Chromium DOM E2E pass — guarded host_exec + turn-scoped secret lease.
//
// Exercises the full real stack:
//   1. Session runs in UNMANAGED mode (proving host_exec STILL pauses for
//      explicit operator approval).
//   2. Agent calls request_secret with reuse="turn" -> SecretRequestCard renders
//      with the "turn lease" badge -> operator submits a Vault token privately.
//   3. Agent calls host_exec #1 (inspect) with cwd outside the worktree and
//      secretEnv: { VAULT_TOKEN: sref } -> HeldCardView renders with
//      "HOST · UNSANDBOXED" badge, cwd, and "VAULT_TOKEN ← sref_..." chip.
//      Asserts zero horizontal overflow on a 390px mobile viewport too.
//      Operator clicks approve -> subprocess runs, secret is redacted from output.
//   4. Agent calls host_exec #2 (rotate) in the SAME turn reusing the SAME
//      turn-scoped secretRef -> HeldCardView renders again -> operator approves ->
//      turn completes cleanly, zero secret bytes anywhere in the DOM, and
//      turn-scoped secretRef is auto-revoked when the turn ends.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7895;
const MODEL_PORT = 7896;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;
const MODEL_URL = `http://127.0.0.1:${MODEL_PORT}/v1/chat/completions`;
const SECRET_VALUE = "hvs.PlaywrightSecretVaultToken_991122";
const DONE_TEXT = "Done: inspected and rotated host credentials safely.";

function goBin() {
  const candidates = [
    process.env.GO,
    path.join(os.homedir(), ".local", "go", "bin", "go"),
    path.join(os.homedir(), "sdk", "go", "bin", "go"),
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

function extractSecretRefFromMessages(messages) {
  for (let i = messages.length - 1; i >= 0; i--) {
    const m = messages[i];
    if (m && m.role === "tool" && typeof m.content === "string") {
      try {
        const parsed = JSON.parse(m.content);
        if (parsed && typeof parsed.secretRef === "string") {
          return parsed.secretRef;
        }
      } catch (_) {}
    }
  }
  return null;
}

function startStubModel(outsideDir) {
  let step = 0;
  let capturedRef = null;
  const toolResults = [];
  const server = http.createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      if (req.method !== "POST") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ data: [{ id: "qwen" }] }));
        return;
      }
      const parsed = JSON.parse(body || "{}");
      const messages = Array.isArray(parsed.messages) ? parsed.messages : [];
      const lastTool = [...messages].reverse().find((m) => m && m.role === "tool");
      if (lastTool) {
        toolResults.push(String(lastTool.content || ""));
      }
      const ref = extractSecretRefFromMessages(messages);
      if (ref) capturedRef = ref;

      step++;
      if (step === 1) {
        writeSSE(res, {
          choices: [
            {
              delta: {
                tool_calls: [
                  {
                    index: 0,
                    id: "call_secret_1",
                    type: "function",
                    function: {
                      name: "request_secret",
                      arguments: JSON.stringify({
                        label: "Vault 1h token",
                        reason: "Rotate flash1 and MinIO credentials via host_exec",
                        reuse: "turn",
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
      if (step === 2) {
        writeSSE(res, {
          choices: [
            {
              delta: {
                tool_calls: [
                  {
                    index: 0,
                    id: "call_host_1",
                    type: "function",
                    function: {
                      name: "host_exec",
                      arguments: JSON.stringify({
                        command: 'printf "STEP1_LEN=%d ECHO=%s\\n" "${#VAULT_TOKEN}" "$VAULT_TOKEN"',
                        cwd: outsideDir,
                        secretEnv: { VAULT_TOKEN: capturedRef || "missing" },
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
      if (step === 3) {
        writeSSE(res, {
          choices: [
            {
              delta: {
                tool_calls: [
                  {
                    index: 0,
                    id: "call_host_2",
                    type: "function",
                    function: {
                      name: "host_exec",
                      arguments: JSON.stringify({
                        command: 'printf "STEP2_LEN=%d ECHO=%s\\n" "${#VAULT_TOKEN}" "$VAULT_TOKEN"',
                        cwd: outsideDir,
                        secretEnv: { VAULT_TOKEN: capturedRef || "missing" },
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
      writeSSE(res, {
        choices: [{ delta: { content: DONE_TEXT } }],
      });
    });
  });
  return new Promise((resolve) => {
    server.listen(MODEL_PORT, "127.0.0.1", () =>
      resolve({
        server,
        toolResults,
        getRef: () => capturedRef,
        reset: () => {
          step = 0;
          capturedRef = null;
          toolResults.length = 0;
        },
      }),
    );
  });
}

async function startServer(go) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-hostexec-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-hostexec-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_INFERENCE_URL: MODEL_URL,
    HIRDFORGE_WORKBENCH_INFERENCE_API_KEY: "test-key",
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
    HIRDFORGE_WORKBENCH_KEYRING_KEY:
      "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  };
  const proc = spawn(serverBin, [], { env, stdio: "pipe" });
  proc.stdout.on("data", () => {});
  proc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 15000);
  return { proc, dataDir, binDir };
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

let model, server, proj, outsideDir;

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  const repoDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-hostexec-repo-"));
  outsideDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-hostexec-hostdir-"));
  git(repoDir, "init");
  fs.writeFileSync(path.join(repoDir, "README.md"), "host-exec fixture\n");
  git(repoDir, "add", "-A");
  git(
    repoDir,
    "-c", "user.email=fixture@example",
    "-c", "user.name=fixture",
    "commit", "-m", "fixture",
  );
  model = await startStubModel(outsideDir);
  server = await startServer(go);
  proj = await post("/api/v1/projects", { path: repoDir });
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
  if (model) model.server.close();
});

test("D56: turn-scoped secret lease + held host_exec in standard mode", async ({ page }) => {
  model.reset();
  const consoleErrors = [];
  page.on("console", (m) => {
    if (m.type() === "error") consoleErrors.push(m.text());
  });
  page.on("pageerror", (e) => consoleErrors.push(String(e)));

  const th = await post(`/api/v1/projects/${proj.id}/threads`, {
    title: "Vault Cred Rotation",
  });

  await page.setViewportSize({ width: 1280, height: 860 });
  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th.id}"]`).click();

  // Launch session in STANDARD mode — host_exec must hold for operator approval.
  await post(`/api/v1/threads/${th.id}/sessions`, {
    task: "Rotate flash1 credentials using Vault",
    mode: "standard",
  });

  // 1. SecretRequestCard appears with "turn lease" badge.
  const secretCard = page.locator("[data-secret-card]").first();
  await expect(secretCard).toBeVisible({ timeout: 15000 });
  await expect(secretCard.locator('[data-secret-reuse-scope="turn"]')).toHaveText("turn lease");
  await expect(secretCard).toContainText("reusable across approved host_exec calls this turn");

  const secretInput = secretCard.locator("[data-secret-input]");
  await expect(secretInput).toHaveAttribute("type", "text");
  await expect(secretInput).toHaveClass(/secret-masked/);
  await expect(secretInput).toHaveAttribute("autocomplete", "off");
  await expect(secretInput).toHaveAttribute("data-1p-ignore", "true");
  await expect(secretInput).toHaveAttribute("data-lpignore", "true");
  await expect(secretInput).toHaveAttribute("data-bwignore", "true");
  await expect(secretInput).toHaveAttribute("data-form-type", "other");
  await secretInput.fill(SECRET_VALUE);
  await secretCard.locator("[data-secret-submit]").click();
  await expect(secretCard).toBeHidden({ timeout: 10000 });

  // 2. First host_exec call holds in standard mode, showing HOST · UNSANDBOXED + cwd + secretEnv chip.
  const held1 = page.locator('[data-held-card][data-held-status="pending"]').first();
  await expect(held1).toBeVisible({ timeout: 15000 });
  await expect(held1.locator("[data-host-exec-badge]")).toContainText("HOST · UNSANDBOXED");
  await expect(held1.locator("[data-host-exec-cwd]")).toContainText(outsideDir);
  await expect(held1.locator("[data-host-exec-secrets]")).toContainText("VAULT_TOKEN");
  await expect(held1.locator("[data-host-exec-secrets]")).toContainText("sref_");

  // Also verify narrow phone viewport (390px) renders the host_exec card with zero horizontal overflow.
  await page.setViewportSize({ width: 390, height: 844 });
  await page.waitForTimeout(150);
  const mobileOverflow = await page.evaluate(
    () => document.documentElement.scrollWidth - window.innerWidth,
  );
  expect(mobileOverflow).toBeLessThanOrEqual(2);
  await page.setViewportSize({ width: 1280, height: 860 });

  // Approve step 1.
  await held1.locator("[data-approve-btn]").click();

  // 3. Second host_exec call reuses the SAME turn-scoped secretRef and holds again.
  const held2 = page.locator('[data-held-card][data-held-status="pending"]').first();
  await expect(held2).toBeVisible({ timeout: 15000 });
  await expect(held2.locator("[data-host-exec-badge]")).toContainText("HOST · UNSANDBOXED");
  await expect(held2).toContainText("STEP2_LEN=");
  await held2.locator("[data-approve-btn]").click();

  // 4. Turn finishes cleanly with DONE_TEXT, zero secret leakage in DOM or tool outputs.
  await expect(page.locator("body")).toContainText(DONE_TEXT, { timeout: 15000 });
  const bodyText = await page.locator("body").innerText();
  expect(bodyText).not.toContain(SECRET_VALUE);

  const joinedToolOutputs = model.toolResults.join("\n");
  expect(joinedToolOutputs).not.toContain(SECRET_VALUE);
  expect(joinedToolOutputs).toContain(`STEP1_LEN=${SECRET_VALUE.length}`);
  expect(joinedToolOutputs).toContain(`STEP2_LEN=${SECRET_VALUE.length}`);
  expect(joinedToolOutputs).toContain("[REDACTED:VAULT_TOKEN]");

  // 5. Verify secret_ref_id is no longer available once runSession settles (auto-revoked at turn end).
  await expect
    .poll(
      async () => {
        const reqRes = await fetch(`${BASE}/api/v1/threads/${th.id}/secret-requests`);
        const reqBody = await reqRes.json();
        return {
          len: reqBody.secret_requests.length,
          reuse: reqBody.secret_requests[0]?.reuse_scope,
          refId: reqBody.secret_requests[0]?.secret_ref_id || null,
        };
      },
      { timeout: 10000 },
    )
    .toEqual({ len: 1, reuse: "turn", refId: null });

  expect(consoleErrors).toEqual([]);
});

test("D56: host_exec runs automatically without approval in unmanaged mode and still redacts secrets", async ({ page }) => {
  model.reset();
  const consoleErrors = [];
  page.on("console", (m) => {
    if (m.type() === "error") consoleErrors.push(m.text());
  });
  page.on("pageerror", (e) => consoleErrors.push(String(e)));

  const th = await post(`/api/v1/projects/${proj.id}/threads`, {
    title: "Vault Cred Rotation Unmanaged",
  });

  await page.setViewportSize({ width: 1280, height: 860 });
  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th.id}"]`).click();

  await post(`/api/v1/threads/${th.id}/sessions`, {
    task: "Rotate flash1 credentials unattended",
    mode: "unmanaged",
  });

  // 1. SecretRequestCard still prompts the operator privately.
  const secretCard = page.locator("[data-secret-card]").first();
  await expect(secretCard).toBeVisible({ timeout: 15000 });
  await secretCard.locator("[data-secret-input]").fill(SECRET_VALUE);
  await secretCard.locator("[data-secret-submit]").click();
  await expect(secretCard).toBeHidden({ timeout: 10000 });

  // 2. Both host_exec calls run straight through without creating any pending approval card.
  await expect(page.locator("body")).toContainText(DONE_TEXT, { timeout: 15000 });
  await expect(page.locator('[data-held-card][data-held-status="pending"]')).toHaveCount(0);

  const heldRes = await fetch(`${BASE}/api/v1/threads/${th.id}/held`);
  const heldBody = await heldRes.json();
  expect(heldBody.decisions || []).toHaveLength(0);

  const bodyText = await page.locator("body").innerText();
  expect(bodyText).not.toContain(SECRET_VALUE);

  const joinedToolOutputs = model.toolResults.join("\n");
  expect(joinedToolOutputs).not.toContain(SECRET_VALUE);
  expect(joinedToolOutputs).toContain(`STEP1_LEN=${SECRET_VALUE.length}`);
  expect(joinedToolOutputs).toContain(`STEP2_LEN=${SECRET_VALUE.length}`);
  expect(joinedToolOutputs).toContain("[REDACTED:VAULT_TOKEN]");

  expect(consoleErrors).toEqual([]);
});
