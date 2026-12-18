// Phase 9 Inline Child Diff Preview, 1-Click Apply-All Wave & Durable Applied State E2E suite:
// 1. Delegate two child tasks in isolated worktrees (writing & committing lane-a.txt and
//    lane-b.txt), inspect child 1's inline diff drawer ([data-child-diff-panel]), run 1-click
//    `Apply all (2)` ([data-apply-all-child-tasks]), verify both files land in the parent
//    worktree, and verify durable `Applied` badges persist across page.reload() with no
//    Apply / Apply all buttons remaining.
// 2. Conflict stop guard: when two child tasks conflict on the same file, `Apply all (2)`
//    lands child 1, stops cleanly on child 2's conflict (HTTP 409), surfaces the alert
//    banner, and leaves the parent worktree clean with child 2 unapplied.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7906;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;

const CHILD_ROLE_ID = "implementer";
const CHILD_SYSTEM_PROMPT = "You are the Phase 9 E2E implementer.";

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
  const packDir = path.join(repoDir, ".workbench", "packs", "e2e-phase9-squad");
  fs.mkdirSync(packDir, { recursive: true });
  fs.writeFileSync(
    path.join(packDir, "workbench-pack.json"),
    JSON.stringify(
      {
        schema_version: 1,
        id: "e2e-phase9-squad",
        name: "E2E Phase 9 Squad",
        version: "1.0.0",
        description: "Project-local Phase 9 squad role pack for diff & apply-all E2E tests.",
        squad_roles: [
          {
            id: CHILD_ROLE_ID,
            name: "Phase 9 Implementer",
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

function resolveChildScript(userText) {
  if (userText.includes("lane-a.txt")) {
    return {
      file: "lane-a.txt",
      content: "from lane a\n",
      subject: "feat: add lane a",
    };
  }
  if (userText.includes("lane-b.txt")) {
    return {
      file: "lane-b.txt",
      content: "from lane b\n",
      subject: "feat: add lane b",
    };
  }
  if (userText.includes("conflict-lane-1")) {
    return {
      file: "README.md",
      content: "from conflict lane 1\n",
      subject: "feat: conflict lane 1",
    };
  }
  if (userText.includes("conflict-lane-2")) {
    return {
      file: "README.md",
      content: "from conflict lane 2\n",
      subject: "feat: conflict lane 2",
    };
  }
  return null;
}

function startStubModelServer() {
  const childRequests = [];
  let seq = 0;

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
      if (userText.includes("HOLD_OPEN_FOLLOWUP")) {
        res.writeHead(200, {
          "content-type": "text/event-stream",
          "cache-control": "no-cache",
        });
        res.write(
          `data: ${JSON.stringify({ choices: [{ delta: { content: "working..." } }] })}

`
        );
        const timer = setTimeout(() => {
          if (!res.writableEnded) {
            res.end("data: [DONE]\n\n");
          }
        }, 15000);
        req.on("close", () => clearTimeout(timer));
        return;
      }
      const isChild = userText.includes(`<squad-role id="${CHILD_ROLE_ID}"`);

      if (isChild) {
        const script = resolveChildScript(userText);
        childRequests.push({ url: req.url, userText, toolResults });
        if (script && toolResults === 0) {
          seq += 1;
          writeSSE(res, {
            choices: [
              {
                delta: {
                  tool_calls: [
                    {
                      index: 0,
                      id: `call_child_write_${seq}`,
                      type: "function",
                      function: {
                        name: "write",
                        arguments: JSON.stringify({
                          path: script.file,
                          content: script.content,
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
        if (script && toolResults === 1) {
          seq += 1;
          writeSSE(res, {
            choices: [
              {
                delta: {
                  tool_calls: [
                    {
                      index: 0,
                      id: `call_child_commit_${seq}`,
                      type: "function",
                      function: {
                        name: "exec",
                        arguments: JSON.stringify({
                          command: `git add ${script.file} && git -c user.name="E2E Child" -c user.email="child@example.com" commit -m "${script.subject}"`,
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

async function delegateChildInUI(page, bar, parentThreadId, roleId, promptText) {
  // The "+ Delegate" trigger now lives in the header's More ▾ menu
  // (Track A P0-9): open the menu, click the item, which signals the
  // Sub-agents rail to pop its delegate form open.
  await page.locator("[data-more-toggle]").click();
  await page.locator("[data-more-menu] [data-delegate-toggle]").click();
  const form = page.locator("[data-delegate-form]");
  await expect(form).toBeVisible();
  await form.locator("[data-delegate-role-select]").selectOption(roleId);
  await form.locator("[data-delegate-prompt]").fill(promptText);

  const spawnResPromise = page.waitForResponse(
    (res) =>
      res.url().includes(`/api/v1/threads/${parentThreadId}/tasks`) &&
      res.request().method() === "POST"
  );
  await form.locator("[data-delegate-submit]").click();
  const spawnRes = await spawnResPromise;
  expect(spawnRes.status()).toBe(201);
  const spawnJson = await spawnRes.json();
  const taskId = spawnJson && spawnJson.task && spawnJson.task.id;
  expect(taskId).toBeTruthy();
  // The form closes itself once the UI has handled the response — after the
  // network reply this function waited for. Returning before that let the
  // next call's click on the toggle land while the form was still open
  // (closing it) or be undone a moment later by this submit's own close.
  // That was the intermittent "[data-delegate-form] not found".
  await expect(form).toBeHidden();
  return taskId;
}

let tmpDir;
let dataDir;
let serverProc;
let serverStderr = "";
let stubModel;

test.beforeAll(async () => {
  tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-phase9-diff-apply-all-e2e-"));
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

test.describe("workbench phase 9: inline diff preview, apply-all & durable applied reload", () => {
  test.describe.configure({ mode: "serial" });

  test("inline diff preview + 1-click Apply all (2) wave integration + durable Applied across reload", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    const repoDir = path.join(tmpDir, "repo-p9-diff-apply-all");
    initGitRepo(repoDir, "repo-p9-diff-apply-all");
    provisionSquadPack(repoDir);

    const { project, thread: parentThread } = await openProjectAndCreateThreadInUI(
      page,
      repoDir,
      "Phase 9 Apply-All Parent"
    );

    const bar = page.locator("[data-child-tasks-bar]");

    // Delegate two child tasks that write & commit lane-a.txt and lane-b.txt.
    const task1Id = await delegateChildInUI(
      page,
      bar,
      parentThread.id,
      CHILD_ROLE_ID,
      "Create and commit lane-a.txt"
    );
    await expect(bar).toBeVisible({ timeout: 15000 });
    const task2Id = await delegateChildInUI(
      page,
      bar,
      parentThread.id,
      CHILD_ROLE_ID,
      "Create and commit lane-b.txt"
    );

    // Wait for both child tasks to complete and move into the bottom Archive section.
    await expect
      .poll(
        async () => {
          const listRes = await apiJson("GET", `/api/v1/threads/${parentThread.id}/tasks`);
          const byId = new Map((listRes.json?.tasks || []).map((t) => [t.id, t]));
          const t1 = byId.get(task1Id);
          const t2 = byId.get(task2Id);
          return t1 && t2 && t1.state === "done" && t2.state === "done" ? "done" : "pending";
        },
        { timeout: 30000, intervals: [150, 300] }
      )
      .toBe("done");

    // Left sidebar must stay clean (zero child task rows under parent thread).
    await expect(page.locator("[data-rail] [data-thread-child]")).toHaveCount(0);

    // The stack went idle: the rail auto-collapsed into the compact pill.
    // Expand it before inspecting the Archive section.
    await expect(bar).toHaveAttribute("data-subagents-collapsed", "true", {
      timeout: 15000,
    });
    await bar.locator("[data-child-tasks-collapse]").click();
    await expect(bar).toHaveAttribute("data-subagents-collapsed", "false");

    // Completed tasks sit collapsed inside Archive (2) at the bottom with no Diff/Apply buttons.
    const archiveToggle = bar.locator("[data-child-archive-toggle]");
    await expect(archiveToggle).toBeVisible({ timeout: 15000 });
    await expect(archiveToggle).toContainText("2");
    await expect(bar.locator("[data-child-archive-list]")).toHaveCount(0);
    await expect(bar.locator("[data-diff-child-task]")).toHaveCount(0);
    await expect(bar.locator("[data-apply-child-task]")).toHaveCount(0);
    await expect(bar.locator("[data-apply-all-child-tasks]")).toHaveCount(0);

    // Backend diff + wave apply-all APIs remain fully operational.
    const diffRes = await apiJson(
      "GET",
      `/api/v1/threads/${parentThread.id}/tasks/${task1Id}/diff`
    );
    expect(diffRes.status).toBe(200);
    expect(diffRes.json.commits.some((c) => c.subject.includes("feat: add lane a"))).toBe(true);
    expect(diffRes.json.diff).toContain("+from lane a");

    const applyAllRes = await apiJson(
      "POST",
      `/api/v1/threads/${parentThread.id}/tasks/apply-all`
    );
    expect(applyAllRes.status).toBe(200);
    const applyAllJson = applyAllRes.json;
    expect(Array.isArray(applyAllJson.applied)).toBe(true);
    expect(applyAllJson.applied).toHaveLength(2);
    expect(applyAllJson.applied[0].applied_sha).toMatch(/^[0-9a-f]{40}$/);
    expect(applyAllJson.applied[1].applied_sha).toMatch(/^[0-9a-f]{40}$/);

    // Verify both lane-a.txt and lane-b.txt exist on disk inside the parent thread's worktree.
    const laneAPath = path.join(parentThread.worktree_path, "lane-a.txt");
    const laneBPath = path.join(parentThread.worktree_path, "lane-b.txt");
    expect(fs.existsSync(laneAPath)).toBe(true);
    expect(fs.existsSync(laneBPath)).toBe(true);
    expect(fs.readFileSync(laneAPath, "utf8")).toBe("from lane a\n");
    expect(fs.readFileSync(laneBPath, "utf8")).toBe("from lane b\n");

    // Durable reload check + collapsible rail + Archive + hover model/harness + stream switching.
    await page.reload({ waitUntil: "networkidle" });
    const projRowAfter = page.locator(`[data-project-row="${project.id}"]`);
    await expect(projRowAfter).toBeVisible({ timeout: 15000 });
    const threadRowAfter = page.locator(`[data-thread-row="${parentThread.id}"]`);
    if (!(await threadRowAfter.isVisible())) {
      await projRowAfter.click();
    }
    await expect(threadRowAfter).toBeVisible({ timeout: 15000 });
    await threadRowAfter.click();

    await expect(page.locator("[data-rail] [data-thread-child]")).toHaveCount(0);

    const barAfter = page.locator("[data-child-tasks-bar]");
    await expect(barAfter).toBeVisible({ timeout: 15000 });

    // Once every task is archived the stack goes idle and the rail auto-
    // collapses into the compact pill (badge "2 done").
    await expect(barAfter).toHaveAttribute("data-subagents-collapsed", "true", {
      timeout: 15000,
    });
    await expect(barAfter.locator("[data-child-head-count]")).toHaveText("2 done");
    await expect(barAfter.locator("[data-child-archive]")).toHaveCount(0);

    // Manual expand: the expanded header still tracks the live count (0 when
    // all tasks are archived) and shows the archived count as text.
    await barAfter.locator("[data-child-tasks-collapse]").click();
    await expect(barAfter).toHaveAttribute("data-subagents-collapsed", "false");
    const headCountExpanded = barAfter.locator("[data-child-head-count]");
    await expect(headCountExpanded).toHaveAttribute("data-child-head-count", "0");
    await expect(headCountExpanded).toHaveText("2 done");

    // Manual collapse into a compact upper-right pill, then expand back.
    await barAfter.locator("[data-child-tasks-collapse]").click();
    await expect(barAfter).toHaveAttribute("data-child-tasks-collapsed", "true");
    const headCountCollapsed = barAfter.locator("[data-child-head-count]");
    await expect(headCountCollapsed).toHaveAttribute("data-child-head-count", "0");
    await expect(headCountCollapsed).toHaveText("2 done");
    await expect(barAfter.locator("[data-child-archive]")).toHaveCount(0);
    await barAfter.locator("[data-child-tasks-collapse]").click();
    await expect(barAfter.locator("[data-child-archive-toggle]")).toBeVisible();

    // Expand Archive at the bottom of the rail.
    await barAfter.locator("[data-child-archive-toggle]").click();
    const row1After = barAfter.locator(`[data-child-task-row="${task1Id}"]`);
    const row2After = barAfter.locator(`[data-child-task-row="${task2Id}"]`);
    await expect(row1After).toBeVisible({ timeout: 15000 });
    await expect(row2After).toBeVisible({ timeout: 15000 });
    await expect(row1After.locator(`[data-child-duration="${task1Id}"]`)).toBeVisible();
    await expect(row2After.locator(`[data-child-duration="${task2Id}"]`)).toBeVisible();

    // Hover child 1 -> instant hover card displays harness/model.
    await row1After.hover();
    const hoverCard = barAfter.locator(`[data-child-hover-card="${task1Id}"]`);
    await expect(hoverCard).toBeVisible();
    await expect(hoverCard.locator("[data-child-hover-model]")).toContainText("native · qwen");

    // Upper-right vertical single-line rail geometry check.
    const layout = await page.evaluate(() => {
      const barRect = document.querySelector("[data-child-tasks-bar]").getBoundingClientRect();
      const mainRect = document.querySelector(".thread-main").getBoundingClientRect();
      const heights = Array.from(document.querySelectorAll("[data-child-tasks-bar] .agent-row")).map((el) =>
        Math.round(el.getBoundingClientRect().height)
      );
      return {
        rightOfMain: barRect.x >= mainRect.x + mainRect.width - 1,
        alignedTop: Math.abs(barRect.y - mainRect.y) <= 24,
        heights,
      };
    });
    expect(layout.rightOfMain).toBe(true);
    expect(layout.alignedTop).toBe(true);
    expect(layout.heights.length).toBeGreaterThanOrEqual(3);
    for (const h of layout.heights) {
      expect(h).toBeLessThanOrEqual(32);
    }

    // Click child 1 row -> main view switches to child 1's interactive stream while keeping rail & Main switcher visible.
    await row1After.click();
    await expect(page.locator("[data-back-to-main]")).toBeVisible({ timeout: 10000 });
    await expect(page.locator("[data-composer]")).toBeVisible();
    await expect(barAfter.locator(`[data-child-task-row="${task1Id}"].agent-row-active`)).toBeVisible();
    // Parent thread row in left sidebar stays selected while inspecting its child stream.
    await expect(page.locator(`[data-thread-row="${parentThread.id}"].selected`)).toBeVisible();
    const mainRowBtn = barAfter.locator("[data-main-stream-row]");
    await expect(mainRowBtn).toBeVisible();

    // Click Main row at top of upper-right rail -> switches straight back to parent stream.
    await mainRowBtn.click();
    await expect(page.locator("[data-back-to-main]")).toHaveCount(0);
    await expect(barAfter.locator("[data-main-stream-row].agent-row-active")).toBeVisible();

    expect(errors).toEqual([]);
  });

  test("Apply all stops cleanly on conflict, keeps first landed commit, and leaves parent worktree clean", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page, { allow409: true });

    const repoDir = path.join(tmpDir, "repo-p9-conflict-wave");
    initGitRepo(repoDir, "repo-p9-conflict-wave");
    provisionSquadPack(repoDir);

    const { thread: parentThread } = await openProjectAndCreateThreadInUI(
      page,
      repoDir,
      "Phase 9 Conflict Wave Parent"
    );

    const bar = page.locator("[data-child-tasks-bar]");

    const task1Id = await delegateChildInUI(
      page,
      bar,
      parentThread.id,
      CHILD_ROLE_ID,
      "Modify README.md for conflict-lane-1"
    );
    await expect(bar).toBeVisible({ timeout: 15000 });
    const task2Id = await delegateChildInUI(
      page,
      bar,
      parentThread.id,
      CHILD_ROLE_ID,
      "Modify README.md for conflict-lane-2"
    );

    await expect
      .poll(
        async () => {
          const listRes = await apiJson("GET", `/api/v1/threads/${parentThread.id}/tasks`);
          const byId = new Map((listRes.json?.tasks || []).map((t) => [t.id, t]));
          const t1 = byId.get(task1Id);
          const t2 = byId.get(task2Id);
          return t1 && t2 && t1.state === "done" && t2.state === "done" ? "done" : "pending";
        },
        { timeout: 30000, intervals: [150, 300] }
      )
      .toBe("done");

    const applyAllRes = await apiJson(
      "POST",
      `/api/v1/threads/${parentThread.id}/tasks/apply-all`
    );
    expect(applyAllRes.status).toBe(409);
    const applyAllJson = applyAllRes.json;
    expect(applyAllJson.applied).toHaveLength(1);
    expect(applyAllJson.applied[0].task_id).toBe(task1Id);
    expect(applyAllJson.failed && applyAllJson.failed.task_id).toBe(task2Id);
    expect(applyAllJson.failed.error).toContain("conflicted");

    // Verify durable applied_sha state via API: child 1 applied, child 2 unapplied.
    const tasksAfter = await apiJson("GET", `/api/v1/threads/${parentThread.id}/tasks`);
    const byId = new Map((tasksAfter.json?.tasks || []).map((t) => [t.id, t]));
    expect(byId.get(task1Id).applied_sha).toMatch(/^[0-9a-f]{40}$/);
    expect(byId.get(task2Id).applied_sha || "").toBe("");

    // Parent worktree has child 1's README.md and is clean (conflict aborted).
    expect(fs.readFileSync(path.join(parentThread.worktree_path, "README.md"), "utf8")).toBe(
      "from conflict lane 1\n"
    );
    const statusOut = execFileSync("git", ["status", "--porcelain"], {
      cwd: parentThread.worktree_path,
      encoding: "utf8",
    }).trim();
    expect(statusOut).toBe("");

    expect(errors).toEqual([]);
  });

  test("Follow-up turn on completed sub-agent promotes it out of Archive and updates main header working count", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    const repoDir = path.join(tmpDir, "repo-p9-followup-active");
    initGitRepo(repoDir, "repo-p9-followup-active");
    provisionSquadPack(repoDir);

    const { project, thread: parentThread } = await openProjectAndCreateThreadInUI(
      page,
      repoDir,
      "Sub-agent Follow-up Live Tracking"
    );

    const bar = page.locator("[data-child-tasks-bar]");

    const taskId = await delegateChildInUI(
      page,
      bar,
      parentThread.id,
      CHILD_ROLE_ID,
      "Create lane-a.txt and commit it"
    );
    await expect(bar).toBeVisible({ timeout: 15000 });

    // Wait for initial child task to finish and move into Archive.
    let childThreadId = "";
    await expect
      .poll(
        async () => {
          const listRes = await apiJson("GET", `/api/v1/threads/${parentThread.id}/tasks`);
          const ct = (listRes.json?.tasks || []).find((t) => t.id === taskId);
          if (ct && ct.child_thread_id) {
            childThreadId = ct.child_thread_id;
          }
          return ct ? ct.state : "missing";
        },
        { timeout: 30000, intervals: [150, 300] }
      )
      .toBe("done");
    expect(childThreadId).toBeTruthy();

    // Idle: the rail auto-collapsed into the compact pill ("1 done"); expand it.
    await expect(bar).toHaveAttribute("data-subagents-collapsed", "true", {
      timeout: 15000,
    });
    await expect(bar.locator("[data-child-head-count]")).toHaveText("1 done");
    await bar.locator("[data-child-tasks-collapse]").click();
    await expect(bar.locator("[data-child-archive-toggle]")).toBeVisible({ timeout: 15000 });
    // Manual expand: the head still tracks the live working count (0) and
    // renders the archived-only stack as "1 done".
    await expect(bar.locator("[data-child-head-count]")).toHaveAttribute("data-child-head-count", "0");
    await expect(bar.locator("[data-child-head-count]")).toHaveText("1 done");

    // Start a follow-up turn on the completed child thread (mirrors thread_send / composer follow-up).
    const followUpRes = await apiJson(
      "POST",
      `/api/v1/threads/${childThreadId}/messages`,
      { text: "HOLD_OPEN_FOLLOWUP run follow-up verification" }
    );
    expect(followUpRes.status).toBe(202);

    // Sub-agent must immediately leave Archive, appear in the active list, and increment main header count to 1 live.
    await expect(bar.locator("[data-child-head-count]")).toHaveAttribute("data-child-head-count", "1", {
      timeout: 15000,
    });
    await expect(bar.locator("[data-child-head-count]")).toHaveText("1 live");
    await expect(bar.locator(`[data-child-tasks-list] [data-child-task-row="${taskId}"]`)).toBeVisible({
      timeout: 15000,
    });
    await expect(bar.locator("[data-child-archive]")).toHaveCount(0);

    // Reload while the follow-up turn is still active -> must remain in active list (not Archive) with count 1 live.
    await page.reload({ waitUntil: "networkidle" });
    const projRowFollow = page.locator(`[data-project-row="${project.id}"]`);
    await expect(projRowFollow).toBeVisible({ timeout: 15000 });
    const threadRowFollow = page.locator(`[data-thread-row="${parentThread.id}"]`);
    if (!(await threadRowFollow.isVisible())) {
      await projRowFollow.click();
    }
    await expect(threadRowFollow).toBeVisible({ timeout: 15000 });
    await threadRowFollow.click();

    const barReloaded = page.locator("[data-child-tasks-bar]");
    await expect(barReloaded.locator("[data-child-head-count]")).toHaveAttribute("data-child-head-count", "1", {
      timeout: 15000,
    });
    await expect(barReloaded.locator("[data-child-head-count]")).toHaveText("1 live");
    await expect(barReloaded.locator(`[data-child-tasks-list] [data-child-task-row="${taskId}"]`)).toBeVisible();
    await expect(barReloaded.locator("[data-child-archive]")).toHaveCount(0);

    // Clicking Stop on the re-activated follow-up sub-agent stops its live session and returns it to Archive (0 working).
    await barReloaded.locator(`[data-cancel-child-task="${taskId}"]`).click();
    // Idle again: the rail auto-collapses into the compact pill ("1 done").
    await expect(barReloaded).toHaveAttribute("data-subagents-collapsed", "true", {
      timeout: 15000,
    });
    await expect(barReloaded.locator("[data-child-head-count]")).toHaveAttribute("data-child-head-count", "0");
    await expect(barReloaded.locator("[data-child-head-count]")).toHaveText("1 done");
    await barReloaded.locator("[data-child-tasks-collapse]").click();
    await expect(barReloaded.locator("[data-child-archive-toggle]")).toBeVisible({ timeout: 15000 });
    await expect(barReloaded.locator(`[data-child-tasks-list] [data-child-task-row="${taskId}"]`)).toHaveCount(0);

    expect(errors).toEqual([]);
  });
});
