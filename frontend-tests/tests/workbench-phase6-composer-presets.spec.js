// Phase 6 Pack-Powered Composer & 1-Click Pack Loop Presets E2E regression suite:
// 1. Thread /surface exposes pack_loop_presets and pack_squad_roles alongside pack_skills.
// 2. Composer / slash-command autocomplete filters and inserts built-in and project pack skills.
// 3. Submitting a /pack-skill slash command expands its markdown into the model turn and records skill.pack_invoked.
// 4. 1-click Pack Loop Preset selector in ThreadLoopsBar pre-fills cross-model review fields.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7903;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;

const SKILL_SENTINEL =
  "P6_MARKER_SENTINEL: verify all auth headers and unit tests.";
const STUB_REPLY = "P6 stub reply: auth boundary verified.";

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

function attachErrorListeners(page) {
  const errors = [];
  page.on("pageerror", (err) => errors.push(`pageerror: ${err.message}`));
  page.on("console", (msg) => {
    if (msg.type() === "error") errors.push(`console.error: ${msg.text()}`);
  });
  return errors;
}

function writeSSE(res, chunk) {
  res.writeHead(200, {
    "content-type": "text/event-stream",
    "cache-control": "no-cache",
  });
  res.end(`data: ${JSON.stringify(chunk)}\n\ndata: [DONE]\n\n`);
}

function startStubModelServer() {
  const completionRequests = [];
  const server = http.createServer((req, res) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      const rawBody = Buffer.concat(chunks).toString("utf8");
      if (req.method !== "POST") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ data: [{ id: "qwen" }] }));
        return;
      }

      let parsed = null;
      try {
        parsed = JSON.parse(rawBody || "{}");
      } catch (_) {
        parsed = null;
      }
      completionRequests.push({
        url: req.url,
        raw: rawBody,
        body: parsed,
      });

      if (parsed && parsed.stream === false) {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(
          JSON.stringify({
            id: "stub-cmpl-1",
            object: "chat.completion",
            choices: [
              {
                index: 0,
                message: { role: "assistant", content: STUB_REPLY },
                finish_reason: "stop",
              },
            ],
          })
        );
        return;
      }

      writeSSE(res, {
        choices: [{ delta: { content: STUB_REPLY } }],
      });
    });
  });

  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      resolve({
        server,
        completionRequests,
        url: `http://127.0.0.1:${addr.port}/v1/chat/completions`,
      });
    });
  });
}

function readThreadEventsFromDB(dataDir, threadId) {
  const dbPath = path.join(dataDir, "state.sqlite");
  if (!fs.existsSync(dbPath)) return [];
  const out = execFileSync(
    "python3",
    [
      "-c",
      [
        "import json, sqlite3, sys",
        "conn = sqlite3.connect(sys.argv[1], timeout=5.0)",
        "rows = conn.execute('SELECT id, thread_id, session_id, ts, kind, payload_json FROM events WHERE thread_id = ? ORDER BY id', (sys.argv[2],)).fetchall()",
        "print(json.dumps([{'id': r[0], 'thread_id': r[1], 'session_id': r[2], 'ts': r[3], 'kind': r[4], 'payload': json.loads(r[5]) if r[5] else None} for r in rows]))",
      ].join("\n"),
      dbPath,
      threadId,
    ],
    { encoding: "utf8" }
  );
  return JSON.parse(out || "[]");
}

let tmpDir;
let dataDir;
let serverProc;
let serverStderr = "";
let stubModel;
let sharedThread;

test.beforeAll(async () => {
  tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-phase6-composer-e2e-"));
  dataDir = path.join(tmpDir, "data");

  stubModel = await startStubModelServer();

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
      HIRDFORGE_WORKBENCH_INFERENCE_URL: stubModel.url,
      HIRDFORGE_WORKBENCH_INFERENCE_API_KEY: "test-key",
      HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
      HIRDFORGE_WORKBENCH_PACKS_DIR: "",
    },
    stdio: "pipe",
  });
  serverProc.stdout.on("data", () => {});
  serverProc.stderr.on("data", (chunk) => {
    serverStderr += chunk.toString("utf8");
  });
  await waitForPort(SERVER_PORT, 15000);
});

test.afterAll(async () => {
  if (serverProc && serverProc.exitCode === null) {
    const exited = new Promise((resolve) => serverProc.once("exit", resolve));
    serverProc.kill("SIGTERM");
    await Promise.race([
      exited,
      new Promise((resolve) => setTimeout(resolve, 5000)),
    ]);
    if (serverProc.exitCode === null) {
      const killed = new Promise((resolve) => serverProc.once("exit", resolve));
      serverProc.kill("SIGKILL");
      await Promise.race([
        killed,
        new Promise((resolve) => setTimeout(resolve, 2000)),
      ]);
    }
  }
  if (stubModel && stubModel.server) {
    await new Promise((resolve) => stubModel.server.close(resolve));
  }
  if (tmpDir) {
    fs.rmSync(tmpDir, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
  }
});

test.describe("workbench phase 6: pack-powered composer & loop presets", () => {
  test.describe.configure({ mode: "serial" });

  test("thread /surface exposes pack_loop_presets and pack_squad_roles alongside pack_skills", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    const repoDir = path.join(tmpDir, "repo-p6-pack");
    initGitRepo(repoDir, "repo-p6-pack");

    const packsDir = path.join(repoDir, ".workbench", "packs");
    fs.mkdirSync(packsDir, { recursive: true });
    fs.writeFileSync(
      path.join(packsDir, "p6-repo.workbench-pack.json"),
      JSON.stringify(
        {
          schema_version: 1,
          id: "p6-repo-pack",
          name: "P6 Repo Pack",
          version: "1.0.0",
          description: "Project-local Phase 6 pack with skill, loop preset, and squad role.",
          skills: [
            {
              name: "P6 Audit",
              command: "/p6-audit",
              description: "Check P6 invariants.",
              content: SKILL_SENTINEL,
            },
          ],
          loops: [
            {
              id: "p6-fast-loop",
              name: "P6 Fast Verify",
              kind: "verify-until-green",
              max_iterations: 3,
              verify_command: "echo p6-ok",
            },
          ],
          squad_roles: [
            {
              id: "p6-auditor",
              role: "security-auditor",
              name: "P6 Auditor",
              model: "claude-opus-5-5",
            },
          ],
        },
        null,
        2
      )
    );

    const projectRes = await apiJson("POST", "/api/v1/projects", {
      path: repoDir,
    });
    expect(projectRes.status).toBeLessThan(300);
    const project = projectRes.json;
    expect(project && project.id).toBeTruthy();

    const threadRes = await apiJson(
      "POST",
      `/api/v1/projects/${project.id}/threads`,
      { title: "Phase 6 Composer & Presets Thread" }
    );
    expect(threadRes.status).toBeLessThan(300);
    sharedThread = threadRes.json;
    expect(sharedThread && sharedThread.id).toBeTruthy();

    const surfaceRes = await apiJson(
      "GET",
      `/api/v1/threads/${sharedThread.id}/surface`
    );
    expect(surfaceRes.status).toBe(200);
    const surface = surfaceRes.json;
    expect(surface).toBeTruthy();
    expect(Array.isArray(surface.pack_skills)).toBe(true);
    expect(Array.isArray(surface.pack_loop_presets)).toBe(true);
    expect(Array.isArray(surface.pack_squad_roles)).toBe(true);

    const skillsByCmd = new Map(
      surface.pack_skills.map((s) => [s.command, s])
    );
    expect(skillsByCmd.has("/wave-plan")).toBe(true);
    expect(skillsByCmd.has("/go-audit")).toBe(true);
    expect(skillsByCmd.has("/pr-checklist")).toBe(true);
    const p6Skill = skillsByCmd.get("/p6-audit");
    expect(p6Skill).toBeTruthy();
    expect(p6Skill.pack_source).toBe("project");

    const crossAuditLoop = surface.pack_loop_presets.find(
      (l) => l.id === "cross-model-audit-loop"
    );
    expect(crossAuditLoop).toBeTruthy();
    expect(crossAuditLoop.review_harness).toBe("claude-code");
    expect(crossAuditLoop.review_model).toBe("claude-opus-5-5");

    const p6FastLoop = surface.pack_loop_presets.find(
      (l) => l.id === "p6-fast-loop"
    );
    expect(p6FastLoop).toBeTruthy();
    expect(p6FastLoop.pack_source).toBe("project");

    const squadRoles = surface.pack_squad_roles;
    for (const builtinId of [
      "qb",
      "systems-backend",
      "frontend-e2e",
      "security-auditor",
    ]) {
      expect(
        squadRoles.some(
          (r) =>
            r.pack_id === "hirdforge-multi-model-squad" && r.id === builtinId
        )
      ).toBe(true);
    }
    const p6Auditor = squadRoles.find((r) => r.id === "p6-auditor");
    expect(p6Auditor).toBeTruthy();
    expect(p6Auditor.pack_source).toBe("project");
    expect(p6Auditor.model).toBe("claude-opus-5-5");

    expect(errors).toEqual([]);
  });

  test("composer / slash-command autocomplete filters and inserts built-in and project pack skills", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);
    expect(sharedThread && sharedThread.id).toBeTruthy();

    const surfaceReady = page.waitForResponse(
      (res) =>
        res.url().includes(`/api/v1/threads/${sharedThread.id}/surface`) &&
        res.status() === 200
    );
    await page.goto(`${BASE}/#thread/${sharedThread.id}`);
    await surfaceReady;

    const input = page.locator("[data-composer-input]");
    await expect(input).toBeVisible();
    await input.click();
    await input.pressSequentially("/");

    const menu = page.locator("[data-slash-menu]");
    await expect(menu).toBeVisible();
    await expect(menu.locator('[data-slash-item="/wave-plan"]')).toBeVisible();
    await expect(menu.locator('[data-slash-item="/go-audit"]')).toBeVisible();
    await expect(menu.locator('[data-slash-item="/p6-audit"]')).toBeVisible();

    await input.pressSequentially("p6");
    await expect(input).toHaveValue("/p6");
    await expect(menu.locator('[data-slash-item="/p6-audit"]')).toBeVisible();
    await expect(menu.locator('[data-slash-item="/wave-plan"]')).toHaveCount(0);

    await input.press("Enter");
    await expect(menu).toHaveCount(0);
    await expect(input).toHaveValue("/p6-audit ");

    expect(errors).toEqual([]);
  });

  test("submitting a /pack-skill slash command expands its markdown into the model turn and records skill.pack_invoked", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);
    expect(sharedThread && sharedThread.id).toBeTruthy();

    const requestsBefore = stubModel.completionRequests.length;

    const surfaceReady = page.waitForResponse(
      (res) =>
        res.url().includes(`/api/v1/threads/${sharedThread.id}/surface`) &&
        res.status() === 200
    );
    await page.goto(`${BASE}/#thread/${sharedThread.id}`);
    await surfaceReady;

    const input = page.locator("[data-composer-input]");
    await expect(input).toBeVisible();
    await input.fill("/p6-audit check auth boundary");
    await page.locator("[data-send-btn]").click();

    const turn = page.locator("[data-turn]").first();
    await expect(turn.locator('[data-turn-state="finished"]')).toBeVisible({
      timeout: 30000,
    });
    await expect(turn.locator('[data-msg-role="user"]')).toContainText(
      "/p6-audit check auth boundary"
    );
    await expect(turn.locator('[data-msg-role="assistant"]')).toContainText(
      STUB_REPLY
    );

    await expect
      .poll(() => stubModel.completionRequests.length, {
        timeout: 10000,
        intervals: [100, 250],
      })
      .toBeGreaterThan(requestsBefore);

    const captured = stubModel.completionRequests
      .slice(requestsBefore)
      .map((req) => req.raw)
      .join("\n");
    expect(captured).toContain(SKILL_SENTINEL);
    expect(captured).toContain("check auth boundary");

    await expect
      .poll(
        () => {
          const evs = readThreadEventsFromDB(dataDir, sharedThread.id);
          return evs.find(
            (e) =>
              e.kind === "skill.pack_invoked" &&
              e.payload &&
              e.payload.command === "/p6-audit"
          );
        },
        { timeout: 10000, intervals: [100, 250] }
      )
      .toBeTruthy();

    const invokedEvent = readThreadEventsFromDB(dataDir, sharedThread.id).find(
      (e) => e.kind === "skill.pack_invoked"
    );
    expect(invokedEvent.kind).toBe("skill.pack_invoked");
    expect(invokedEvent.payload.command).toBe("/p6-audit");
    expect(invokedEvent.payload.pack_id).toBe("p6-repo-pack");
    expect(invokedEvent.payload.pack_source).toBe("project");
    expect(serverStderr).toContain("skill.pack_invoked");
    expect(serverStderr).toContain("command=/p6-audit");

    expect(errors).toEqual([]);
  });

  test("1-click Pack Loop Preset selector in ThreadLoopsBar pre-fills cross-model review fields", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);
    expect(sharedThread && sharedThread.id).toBeTruthy();

    const surfaceReady = page.waitForResponse(
      (res) =>
        res.url().includes(`/api/v1/threads/${sharedThread.id}/surface`) &&
        res.status() === 200
    );
    await page.goto(`${BASE}/#thread/${sharedThread.id}`);
    await surfaceReady;

    await expect(page.locator("[data-more-toggle]")).toBeVisible();
    // Loops now lives inside the header's More ▾ menu.
    await page.locator("[data-more-toggle]").click();
    await expect(page.locator("[data-loops-toggle]")).toBeVisible();
    await expect(page.locator("[data-loops-bar]")).toBeHidden();
    await page.locator("[data-loops-toggle]").click();
    const loopsBar = page.locator("[data-loops-bar]");
    await expect(loopsBar).toBeVisible();

    await loopsBar.locator("[data-loop-start-toggle]").click();
    await expect(loopsBar.locator("[data-loop-start-form]")).toBeVisible();

    const presetSelect = loopsBar.locator("[data-loop-preset-select]");
    await expect(presetSelect).toBeVisible();
    await presetSelect.selectOption(
      "hirdforge-multi-model-squad:cross-model-audit-loop"
    );

    await expect(loopsBar.locator("[data-loop-kind]")).toHaveValue(
      "implement-review-fix"
    );
    await expect(loopsBar.locator("[data-loop-review-harness]")).toHaveValue(
      "claude-code"
    );
    await expect(loopsBar.locator("[data-loop-review-model]")).toHaveValue(
      "claude-opus-5-5"
    );
    await expect(loopsBar.locator("[data-loop-review-prompt]")).toHaveValue(
      /APPROVED/
    );

    expect(errors).toEqual([]);
  });
});
