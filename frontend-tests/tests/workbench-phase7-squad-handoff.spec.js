// Phase 7 Squad Role Delegation & Structured Handoff E2E regression suite:
// 1. Thread /surface exposes pack_squad_roles with system_prompt and workspace_strategy
//    for both built-in hirdforge-multi-model-squad roles and project-local packs.
// 2. End-to-end squad-role delegation via `task({squad_role})` injects <squad-role>,
//    executes child work in an isolated worktree, captures structured {commit_sha, files_changed}
//    handoff metadata, and renders it in ChildTasksBar with zero page errors.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7904;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;

const CHILD_ROLE_ID = "e2e-implementer";
const CHILD_SYSTEM_PROMPT = "You are the E2E implementer.";
const CHILD_PROMPT = "create handoff file";
const HANDOFF_FILE = "handoff_note.txt";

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
  const parentRequests = [];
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
      const hasToolResult = msgs.some((m) => m && m.role === "tool");
      const isChild = userText.includes(`<squad-role id="${CHILD_ROLE_ID}"`);

      if (isChild) {
        childRequests.push({ url: req.url, raw: rawBody, body: parsed, userText });
        if (!hasToolResult) {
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
                          content: "handoff note from e2e-implementer\n",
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
          choices: [{ delta: { content: "Child work complete." } }],
        });
        return;
      }

      parentRequests.push({ url: req.url, raw: rawBody, body: parsed, userText });
      if (!hasToolResult) {
        writeSSE(res, {
          choices: [
            {
              delta: {
                tool_calls: [
                  {
                    index: 0,
                    id: "call_parent_task_1",
                    type: "function",
                    function: {
                      name: "task",
                      arguments: JSON.stringify({
                        prompt: CHILD_PROMPT,
                        title: "Squad child",
                        squad_role: CHILD_ROLE_ID,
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
        choices: [{ delta: { content: "Delegated." } }],
      });
    });
  });

  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      resolve({
        server,
        parentRequests,
        childRequests,
        url: `http://127.0.0.1:${addr.port}/v1/chat/completions`,
      });
    });
  });
}

let tmpDir;
let dataDir;
let serverProc;
let serverStderr = "";
let stubModel;
let sharedThread;

test.beforeAll(async () => {
  tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-phase7-squad-handoff-e2e-"));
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
    try {
      fs.rmSync(tmpDir, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
    } catch (_) {
      // Best-effort cleanup of temp dir if a background child process is still exiting.
    }
  }
});

test.describe("workbench phase 7: squad-role delegation & structured handoff", () => {
  test.describe.configure({ mode: "serial" });

  test("/surface exposes pack_squad_roles with system_prompt and workspace_strategy", async () => {
    const repoDir = path.join(tmpDir, "repo-p7-squad");
    initGitRepo(repoDir, "repo-p7-squad");

    const packDir = path.join(repoDir, ".workbench", "packs", "e2e-squad");
    fs.mkdirSync(packDir, { recursive: true });
    fs.writeFileSync(
      path.join(packDir, "workbench-pack.json"),
      JSON.stringify(
        {
          schema_version: 1,
          id: "e2e-squad",
          name: "E2E Squad",
          version: "1.0.0",
          description: "Project-local Phase 7 squad role pack for E2E handoff tests.",
          squad_roles: [
            {
              id: CHILD_ROLE_ID,
              name: "E2E Implementer",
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

    const projectRes = await apiJson("POST", "/api/v1/projects", {
      path: repoDir,
    });
    expect(projectRes.status).toBeLessThan(300);
    const project = projectRes.json;
    expect(project && project.id).toBeTruthy();

    const threadRes = await apiJson(
      "POST",
      `/api/v1/projects/${project.id}/threads`,
      { title: "Phase 7 Squad Handoff Thread" }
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
    expect(Array.isArray(surface.pack_squad_roles)).toBe(true);

    const roles = surface.pack_squad_roles;
    for (const builtinId of [
      "qb",
      "systems-backend",
      "frontend-e2e",
      "security-auditor",
    ]) {
      const role = roles.find(
        (r) => r.pack_id === "hirdforge-multi-model-squad" && r.id === builtinId
      );
      expect(role).toBeTruthy();
      expect(typeof role.system_prompt).toBe("string");
      expect(role.system_prompt.trim().length).toBeGreaterThan(0);
      expect(role.workspace_strategy).toBe("worktree");
    }

    const customRole = roles.find((r) => r.id === CHILD_ROLE_ID);
    expect(customRole).toBeTruthy();
    expect(customRole.pack_id).toBe("e2e-squad");
    expect(customRole.pack_source).toBe("project");
    expect(customRole.harness).toBe("native");
    expect(customRole.model).toBe("qwen");
    expect(customRole.system_prompt).toBe(CHILD_SYSTEM_PROMPT);
    expect(customRole.workspace_strategy).toBe("worktree");
  });

  test("end-to-end squad-role delegation + structured {commit_sha, files_changed} handoff rendered in ChildTasksBar", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);
    expect(sharedThread && sharedThread.id).toBeTruthy();

    // Set unmanaged mode so child `write` executes without an approval pause.
    const patchRes = await apiJson(
      "PATCH",
      `/api/v1/threads/${sharedThread.id}`,
      { access_mode: "unmanaged" }
    );
    expect(patchRes.status).toBe(200);
    expect(patchRes.json && patchRes.json.access_mode).toBe("unmanaged");

    // Start parent turn 1.
    const msgRes = await apiJson(
      "POST",
      `/api/v1/threads/${sharedThread.id}/messages`,
      { text: "Delegate handoff note creation to e2e-implementer." }
    );
    expect(msgRes.status).toBe(202);

    // Wait for child task to reach `done`.
    let childTask = null;
    await expect
      .poll(
        async () => {
          const tasksRes = await apiJson(
            "GET",
            `/api/v1/threads/${sharedThread.id}/tasks`
          );
          if (tasksRes.status !== 200 || !tasksRes.json) return null;
          const list = tasksRes.json.tasks || [];
          childTask = list[0] || null;
          return childTask ? childTask.state : null;
        },
        { timeout: 30000, intervals: [150, 300] }
      )
      .toBe("done");

    expect(childTask).toBeTruthy();
    expect(childTask.squad_role).toBe(CHILD_ROLE_ID);
    expect(childTask.harness_id).toBe("native");
    expect(childTask.commit_sha).toMatch(/^[0-9a-f]{40}$/);
    expect(Array.isArray(childTask.files_changed)).toBe(true);
    expect(childTask.files_changed).toContain(HANDOFF_FILE);

    // Verify child stub request received the <squad-role> prompt wrapper.
    expect(stubModel.childRequests.length).toBeGreaterThanOrEqual(2);
    const childFirstPrompt = stubModel.childRequests[0].userText;
    expect(childFirstPrompt).toContain(`<squad-role id="${CHILD_ROLE_ID}"`);
    expect(childFirstPrompt).toContain(CHILD_SYSTEM_PROMPT);
    expect(childFirstPrompt).toContain(CHILD_PROMPT);

    // Wait for parent turn to finish before inspecting UI.
    await expect
      .poll(
        async () => {
          const histRes = await apiJson(
            "GET",
            `/api/v1/threads/${sharedThread.id}/messages`
          );
          if (histRes.status !== 200 || !histRes.json) return null;
          const turns = histRes.json.turns || [];
          return turns[0] ? turns[0].state : null;
        },
        { timeout: 15000, intervals: [150, 300] }
      )
      .toBe("finished");

    // Open parent thread in browser UI and assert ChildTasksBar rendering.
    const tasksLoaded = page.waitForResponse(
      (res) =>
        res.url().includes(`/api/v1/threads/${sharedThread.id}/tasks`) &&
        res.status() === 200
    );
    await page.goto(`${BASE}/#thread/${sharedThread.id}`);
    await tasksLoaded;

    const bar = page.locator("[data-child-tasks-bar]");
    await expect(bar).toBeVisible({ timeout: 15000 });

    // Left sidebar must not spam child task threads under the parent thread.
    await expect(page.locator("[data-rail] [data-thread-child]")).toHaveCount(0);

    // The rail auto-collapsed when the child finished (idle pill); expand it.
    await expect(bar).toHaveAttribute("data-subagents-collapsed", "true", { timeout: 15000 });
    await bar.locator("[data-child-tasks-collapse]").click();
    await expect(bar).toHaveAttribute("data-subagents-collapsed", "false");

    // Completed sub-agent moves to the Archive section at the bottom of the rail.
    const archiveToggle = bar.locator("[data-child-archive-toggle]");
    await expect(archiveToggle).toBeVisible({ timeout: 15000 });
    await expect(archiveToggle).toContainText("1");
    await archiveToggle.click();

    const row = bar.locator(`[data-child-task-row="${childTask.id}"]`);
    await expect(row).toBeVisible();
    await expect(row).toHaveAttribute("data-child-squad-role", CHILD_ROLE_ID);
    await expect(row).toHaveAttribute("data-child-task-state", "done");

    // Duration is shown; Diff/Apply clutter is absent.
    const dur = row.locator(`[data-child-duration="${childTask.id}"]`);
    await expect(dur).toBeVisible();
    await expect(dur).toHaveText(/^\d+[smh]/);
    await expect(bar.locator("[data-diff-child-task]")).toHaveCount(0);
    await expect(bar.locator("[data-apply-child-task]")).toHaveCount(0);

    // Hovering the sub-agent row reveals model/harness + role in the hover card.
    await row.hover();
    const hoverCard = bar.locator(`[data-child-hover-card="${childTask.id}"]`);
    await expect(hoverCard).toBeVisible();
    await expect(hoverCard.locator("[data-child-hover-model]")).toContainText(
      childTask.model || "worker-model"
    );
    await expect(hoverCard.locator(`[data-child-hover-role="${CHILD_ROLE_ID}"]`)).toBeVisible();

    await expect(
      page.locator('[data-turn] [data-msg-role="assistant"]').first()
    ).toContainText("Delegated.");

    expect(errors).toEqual([]);
  });
});
