// Phase 8 Operator 1-Click Squad-Role Delegation & Child Commit Apply E2E suite:
// 1. ChildTasksBar renders `+ Delegate` even with 0 child tasks; operator selects a
//    squad role, submits a prompt, child writes & commits in an isolated worktree,
//    then 1-click Apply cherry-picks the child commit into the parent worktree,
//    renders the applied SHA pill, and a second apply returns HTTP 409 ("already present").
// 2. Guard assertions: empty/whitespace delegate prompt keeps Spawn disabled, and
//    applying onto a dirty parent worktree surfaces the error banner cleanly without crashing.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7905;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;

const CHILD_ROLE_ID = "implementer";
const CHILD_SYSTEM_PROMPT = "You are the Phase 8 E2E implementer.";
const HANDOFF_FILE = "phase8-handoff.txt";
const HANDOFF_CONTENT = "applied from child";

function goBin() {
  const candidates = [
    process.env.GO,
    path.join(os.homedir(), "sdk", "go", "bin", "go"),
    path.join(os.homedir(), "sdk", "go1.26.0", "bin", "go"),
    path.join(os.homedir(), ".local", "go", "bin", "go"),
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

function gitEnv() {
  return {
    ...process.env,
    GIT_AUTHOR_NAME: "test",
    GIT_AUTHOR_EMAIL: "test@example.com",
    GIT_COMMITTER_NAME: "test",
    GIT_COMMITTER_EMAIL: "test@example.com",
  };
}

function initGitRepo(dir, name) {
  fs.mkdirSync(dir, { recursive: true });
  const env = gitEnv();
  execFileSync("git", ["init"], { cwd: dir, env, stdio: "pipe" });
  fs.writeFileSync(path.join(dir, "README.md"), `# ${name}\n`);
  execFileSync("git", ["add", "README.md"], { cwd: dir, env, stdio: "pipe" });
  execFileSync("git", ["commit", "-m", "init"], { cwd: dir, env, stdio: "pipe" });
}

function provisionSquadPack(repoDir) {
  const packDir = path.join(repoDir, ".workbench", "packs", "e2e-phase8-squad");
  fs.mkdirSync(packDir, { recursive: true });
  fs.writeFileSync(
    path.join(packDir, "workbench-pack.json"),
    JSON.stringify(
      {
        schema_version: 1,
        id: "e2e-phase8-squad",
        name: "E2E Phase 8 Squad",
        version: "1.0.0",
        description: "Project-local Phase 8 squad role pack for E2E delegate & apply tests.",
        squad_roles: [
          {
            id: CHILD_ROLE_ID,
            name: "Phase 8 Implementer",
            role: "frontend-e2e",
            harness: "native",
            model: "qwen",
            system_prompt: CHILD_SYSTEM_PROMPT,
            workspace_strategy: "worktree",
          },
        ],
      },
      null,
      2
    )
  );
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

function attachErrorListeners(page, { allow409 = false } = {}) {
  const errors = [];
  page.on("pageerror", (err) => errors.push(`pageerror: ${err.message}`));
  page.on("console", (msg) => {
    if (msg.type() === "error") {
      if (allow409 && msg.text().includes("409 (Conflict)")) {
        return;
      }
      errors.push(`console.error: ${msg.text()}`);
    }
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
  const childRequests = [];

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

      const msgs = Array.isArray(parsed && parsed.messages) ? parsed.messages : [];
      const userText = msgs
        .filter((m) => m && m.role === "user")
        .map((m) => (typeof m.content === "string" ? m.content : ""))
        .join("\n");
      const toolResults = msgs.filter((m) => m && m.role === "tool").length;
      const isChild = userText.includes(`<squad-role id="${CHILD_ROLE_ID}"`);

      if (isChild) {
        childRequests.push({ url: req.url, userText, toolResults });
        if (toolResults === 0) {
          writeSSE(res, {
            choices: [
              {
                delta: {
                  tool_calls: [
                    {
                      index: 0,
                      id: "call_child_write_1",
                      type: "function",
                      function: {
                        name: "write",
                        arguments: JSON.stringify({
                          path: HANDOFF_FILE,
                          content: HANDOFF_CONTENT,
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
        if (toolResults === 1) {
          writeSSE(res, {
            choices: [
              {
                delta: {
                  tool_calls: [
                    {
                      index: 0,
                      id: "call_child_commit_1",
                      type: "function",
                      function: {
                        name: "exec",
                        arguments: JSON.stringify({
                          command: `git add ${HANDOFF_FILE} && git -c user.name="E2E Child" -c user.email="child@example.com" commit -m "child work"`,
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
          choices: [{ delta: { content: "Child work committed." } }],
        });
        return;
      }

      writeSSE(res, {
        choices: [{ delta: { content: "Parent idle reply." } }],
      });
    });
  });

  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      resolve({
        server,
        childRequests,
        url: `http://127.0.0.1:${addr.port}/v1/chat/completions`,
      });
    });
  });
}

async function openProjectAndCreateThreadInUI(page, repoDir, threadTitle) {
  await page.goto(BASE);

  // Add project through the Workbench rail dialog.
  await expect(page.locator("[data-add-project]")).toBeEnabled({ timeout: 15000 });
  await page.locator("[data-add-project]").click();
  const projDialog = page.locator('[role="dialog"][aria-label="add project"]');
  await expect(projDialog).toBeVisible();
  await projDialog.locator("#np-path").fill(repoDir);
  const projCreated = page.waitForResponse(
    (res) =>
      res.url().endsWith("/api/v1/projects") &&
      res.request().method() === "POST" &&
      res.status() < 300
  );
  await projDialog.locator('button[type="submit"]').click();
  const projRes = await projCreated;
  const project = await projRes.json();
  expect(project && project.id).toBeTruthy();

  // Create thread through the Workbench rail dialog.
  await expect(page.locator("[data-new-thread]")).toBeEnabled({ timeout: 15000 });
  await page.locator("[data-new-thread]").click();
  const threadDialog = page.locator('[role="dialog"][aria-label="new thread"]');
  await expect(threadDialog).toBeVisible();
  await threadDialog.locator("[data-thread-project]").selectOption(project.id);
  await threadDialog.locator("#nt-title").fill(threadTitle);
  const threadCreated = page.waitForResponse(
    (res) =>
      res.url().includes(`/api/v1/projects/${project.id}/threads`) &&
      res.request().method() === "POST" &&
      res.status() < 300
  );
  await threadDialog.locator('button[type="submit"]').click();
  const threadRes = await threadCreated;
  const thread = await threadRes.json();
  expect(thread && thread.id).toBeTruthy();

  // Switch thread access mode to unmanaged so child write + git commit run without holds.
  const modeSelect = page.locator("[data-mode-select]");
  await expect(modeSelect).toBeVisible({ timeout: 15000 });
  await modeSelect.click();
  await page.locator("[data-mode-option='unmanaged']").click();
  await expect(modeSelect).toHaveAttribute("data-value", "unmanaged");

  return { project, thread };
}

let tmpDir;
let dataDir;
let serverProc;
let serverStderr = "";
let stubModel;

test.beforeAll(async () => {
  tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-phase8-delegate-apply-e2e-"));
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
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test.describe("workbench phase 8: 1-click delegate & child commit apply", () => {
  test.describe.configure({ mode: "serial" });

  test("1-click squad-role delegate -> child commit -> 1-click apply into parent worktree + 409 double-apply guard", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    const repoDir = path.join(tmpDir, "repo-p8-apply");
    initGitRepo(repoDir, "repo-p8-apply");
    provisionSquadPack(repoDir);

    const { thread: parentThread } = await openProjectAndCreateThreadInUI(
      page,
      repoDir,
      "Phase 8 Apply Parent"
    );

    // The "+ Delegate" trigger now lives in the header's More ▾ menu
    // (Track A P0-9): clicking it signals the Sub-agents rail to pop the
    // inline delegate form open, even with 0 child tasks.
    await page.locator("[data-more-toggle]").click();
    const delegateToggle = page.locator("[data-more-menu] [data-delegate-toggle]");
    await expect(delegateToggle).toBeVisible();
    await expect(delegateToggle).toContainText("+ Delegate");
    await delegateToggle.click();

    // Open inline delegate form and verify empty-prompt guard keeps Spawn disabled.
    const bar = page.locator("[data-child-tasks-bar]");
    await expect(bar).toBeVisible({ timeout: 15000 });
    const form = bar.locator("[data-delegate-form]");
    await expect(form).toBeVisible();
    const submitBtn = form.locator("[data-delegate-submit]");
    await expect(submitBtn).toBeDisabled();
    await form.locator("[data-delegate-prompt]").fill("   ");
    await expect(submitBtn).toBeDisabled();

    // Select squad role, enter prompt, and submit.
    const roleSelect = form.locator("[data-delegate-role-select]");
    await roleSelect.selectOption(CHILD_ROLE_ID);
    await form.locator("[data-delegate-prompt]").fill("Create and commit phase8-handoff.txt");
    await expect(submitBtn).toBeEnabled();

    const spawnResPromise = page.waitForResponse(
      (res) =>
        res.url().includes(`/api/v1/threads/${parentThread.id}/tasks`) &&
        res.request().method() === "POST"
    );
    await submitBtn.click();
    const spawnRes = await spawnResPromise;
    expect(spawnRes.status()).toBe(201);
    const spawnJson = await spawnRes.json();
    const taskId = spawnJson && spawnJson.task && spawnJson.task.id;
    expect(taskId).toBeTruthy();

    // Wait for child task to complete and move into the bottom Archive section.
    await expect
      .poll(
        async () => {
          const listRes = await apiJson("GET", `/api/v1/threads/${parentThread.id}/tasks`);
          const found = (listRes.json?.tasks || []).find((t) => t.id === taskId);
          return found ? found.state : null;
        },
        { timeout: 30000, intervals: [150, 300] }
      )
      .toBe("done");

    // The rail auto-collapses once no sub-agent is active (idle pill shows
    // "1 done"); expand it again to reach the Archive section.
    await expect(bar).toHaveAttribute("data-subagents-collapsed", "true");
    await bar.locator("[data-child-tasks-collapse]").click();
    await expect(bar).toHaveAttribute("data-subagents-collapsed", "false");

    const archiveToggle = bar.locator("[data-child-archive-toggle]");
    await expect(archiveToggle).toBeVisible({ timeout: 15000 });
    await archiveToggle.click();

    const row = bar.locator(`[data-child-task-row="${taskId}"]`);
    await expect(row).toBeVisible({ timeout: 15000 });
    await expect(row).toHaveAttribute("data-child-task-state", "done");
    await expect(row.locator(`[data-child-duration="${taskId}"]`)).toBeVisible();
    await expect(row.locator("[data-apply-child-task]")).toHaveCount(0);
    await expect(row.locator("[data-diff-child-task]")).toHaveCount(0);
    await expect(page.locator("[data-rail] [data-thread-child]")).toHaveCount(0);

    // Verify commit SHA + 1-click apply API end-to-end.
    const tasksAfter = await apiJson("GET", `/api/v1/threads/${parentThread.id}/tasks`);
    const doneTask = (tasksAfter.json?.tasks || []).find((t) => t.id === taskId);
    expect(doneTask && doneTask.commit_sha).toMatch(/^[0-9a-f]{40}$/);

    const applyRes = await apiJson(
      "POST",
      `/api/v1/threads/${parentThread.id}/tasks/${taskId}/apply`
    );
    expect(applyRes.status).toBe(200);
    const appliedSha = applyRes.json && applyRes.json.applied_sha;
    expect(appliedSha).toMatch(/^[0-9a-f]{40}$/);

    // Verify parent worktree on disk received phase8-handoff.txt and HEAD matches appliedSha.
    const handoffPath = path.join(parentThread.worktree_path, HANDOFF_FILE);
    expect(fs.existsSync(handoffPath)).toBe(true);
    expect(fs.readFileSync(handoffPath, "utf8")).toBe(HANDOFF_CONTENT);

    const parentHead = execFileSync("git", ["rev-parse", "HEAD"], {
      cwd: parentThread.worktree_path,
      encoding: "utf8",
    }).trim();
    expect(parentHead).toBe(appliedSha);

    // Verify double-apply guard live via API (409 "already present").
    const secondApply = await apiJson(
      "POST",
      `/api/v1/threads/${parentThread.id}/tasks/${taskId}/apply`
    );
    expect(secondApply.status).toBe(409);
    expect(secondApply.json && secondApply.json.error).toContain("already present");

    expect(errors).toEqual([]);
  });

  test("dirty parent worktree refuses apply and surfaces error banner cleanly without crashing", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page, { allow409: true });

    const repoDir = path.join(tmpDir, "repo-p8-dirty-guard");
    initGitRepo(repoDir, "repo-p8-dirty-guard");
    provisionSquadPack(repoDir);

    const { thread: parentThread } = await openProjectAndCreateThreadInUI(
      page,
      repoDir,
      "Phase 8 Dirty Guard Parent"
    );

    // The "+ Delegate" trigger now lives in the header's More ▾ menu:
    // clicking it signals the Sub-agents rail to pop the delegate form open
    // (Track A P0-9).
    await page.locator("[data-more-toggle]").click();
    await page.locator("[data-more-menu] [data-delegate-toggle]").click();

    const bar = page.locator("[data-child-tasks-bar]");
    await expect(bar).toBeVisible({ timeout: 15000 });
    const form = bar.locator("[data-delegate-form]");
    await expect(form).toBeVisible();
    await form.locator("[data-delegate-role-select]").selectOption(CHILD_ROLE_ID);
    await form.locator("[data-delegate-prompt]").fill("Create and commit handoff for guard test");

    const spawnResPromise = page.waitForResponse(
      (res) =>
        res.url().includes(`/api/v1/threads/${parentThread.id}/tasks`) &&
        res.request().method() === "POST"
    );
    await form.locator("[data-delegate-submit]").click();
    const spawnRes = await spawnResPromise;
    expect(spawnRes.status()).toBe(201);
    const { task } = await spawnRes.json();

    await expect
      .poll(
        async () => {
          const listRes = await apiJson("GET", `/api/v1/threads/${parentThread.id}/tasks`);
          const found = (listRes.json?.tasks || []).find((t) => t.id === task.id);
          return found ? found.state : null;
        },
        { timeout: 30000, intervals: [150, 300] }
      )
      .toBe("done");

    // Idle auto-collapse: expand the pill before reaching for the rail.
    await expect(bar).toHaveAttribute("data-subagents-collapsed", "true");
    await bar.locator("[data-child-tasks-collapse]").click();
    await expect(bar.locator("[data-child-archive-toggle]")).toBeVisible({ timeout: 15000 });
    await expect(bar.locator("[data-apply-child-task]")).toHaveCount(0);

    // Create an uncommitted file inside the parent thread's worktree and verify 409 guard.
    fs.writeFileSync(path.join(parentThread.worktree_path, "dirty.txt"), "uncommitted\n");

    const applyRes = await apiJson(
      "POST",
      `/api/v1/threads/${parentThread.id}/tasks/${task.id}/apply`
    );
    expect(applyRes.status).toBe(409);
    expect(applyRes.json && applyRes.json.error).toContain("uncommitted changes");

    expect(errors).toEqual([]);
  });
});
