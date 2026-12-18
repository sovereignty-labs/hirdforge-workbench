// Phase 5 Multi-Model Swarm & Pack-Powered Threads E2E regression suite:
// 1. Built-in hirdforge-multi-model-squad pack renders with squad role routing presets.
// 2. Project-local .workbench/packs pack is discovered when project context is selected in Settings.
// 3. Thread /surface exposes built-in and project pack skills alongside user/project skills.
// 4. Cross-model implement-review-fix loop UI captures review_harness/review_model and rejects them on verify-until-green.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7902;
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
  tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-phase5-swarm-e2e-"));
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
      HIRDFORGE_WORKBENCH_PACKS_DIR: "",
    },
    stdio: "pipe",
  });
  serverProc.stdout.on("data", () => {});
  serverProc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 15000);
});

test.afterAll(async () => {
  if (serverProc && serverProc.exitCode === null) {
    const exited = new Promise((r) => serverProc.once("exit", r));
    serverProc.kill("SIGKILL");
    await Promise.race([exited, new Promise((r) => setTimeout(r, 3000))]);
  }
  // Survive the SIGKILL teardown race: retry briefly, then swallow
  // ENOTEMPTY/EBUSY so a dying child never fails a passing suite.
  try {
    if (tmpDir) fs.rmSync(tmpDir, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
  } catch {
    // ignore: leftover /tmp dirs are harmless
  }
});

test.describe("workbench phase 5: multi-model swarm & pack-powered threads", () => {
  test.describe.configure({ mode: "serial" });

  test("built-in hirdforge-multi-model-squad pack renders with squad role routing presets", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    await page.goto(`${BASE}/#settings`);
    await expect(page.locator("[data-packs-section]")).toBeVisible();

    const squadCard = page.locator('[data-pack-card="hirdforge-multi-model-squad"]');
    await expect(squadCard).toBeVisible();
    await expect(squadCard).toContainText(/builtin/i);

    const squadRoles = page.locator(
      '[data-pack-squad-roles="hirdforge-multi-model-squad"]'
    );
    await expect(squadRoles).toBeVisible();

    for (const roleId of [
      "qb",
      "systems-backend",
      "frontend-e2e",
      "security-auditor",
    ]) {
      await expect(
        page.locator(
          `[data-pack-squad-role="hirdforge-multi-model-squad:${roleId}"]`
        )
      ).toBeVisible();
    }

    for (const modelName of [
      "claude-sonnet-5-5",
      "claude-opus-5-5",
      "gemini-4-hydrogen-high",
    ]) {
      await expect(squadRoles).toContainText(modelName);
    }

    expect(errors).toEqual([]);
  });

  test("project-local .workbench/packs pack is discovered when project context is selected in Settings", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    const repoDir = path.join(tmpDir, "repo-proj-pack");
    initGitRepo(repoDir, "repo-proj-pack");

    const packsDir = path.join(repoDir, ".workbench", "packs");
    fs.mkdirSync(packsDir, { recursive: true });
    fs.writeFileSync(
      path.join(packsDir, "repo-squad.workbench-pack.json"),
      JSON.stringify(
        {
          schema_version: 1,
          id: "repo-local-pack",
          name: "Repo Local Pack",
          version: "1.0.0",
          description: "Project-local pack with skill and squad role preset.",
          skills: [
            {
              name: "Repo Check",
              command: "/repo-check",
              description: "Run project-local verification check.",
              content: "# Repo Check\n\nVerify local repository invariants.\n",
            },
          ],
          squad_roles: [
            {
              id: "repo-reviewer",
              role: "security-auditor",
              name: "Repo Reviewer",
              description: "Review repository changes.",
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

    await page.goto(`${BASE}/#settings`);
    await expect(page.locator("[data-packs-section]")).toBeVisible();

    const projectSelect = page.locator("[data-settings-project-select]");
    await expect(projectSelect).toBeVisible();
    await expect(
      projectSelect.locator(`option[value="${project.id}"]`)
    ).toBeAttached();
    await projectSelect.selectOption(project.id);

    await expect(page.locator("[data-packs-project-scope]")).toBeVisible();

    const repoPackCard = page.locator('[data-pack-card="repo-local-pack"]');
    await expect(repoPackCard).toBeVisible();
    await expect(repoPackCard).toContainText("Repo Local Pack");
    await expect(repoPackCard).toContainText("/repo-check");
    await expect(
      repoPackCard.locator(".pill").filter({ hasText: /^project$/i })
    ).toBeVisible();

    const projPacksRes = await apiJson(
      "GET",
      `/api/v1/projects/${project.id}/packs`
    );
    expect(projPacksRes.status).toBe(200);
    const projPacks = Array.isArray(projPacksRes.json)
      ? projPacksRes.json
      : (projPacksRes.json && projPacksRes.json.packs) || [];
    const foundPack = projPacks.find(
      (p) => (p.manifest ? p.manifest.id : p.id) === "repo-local-pack"
    );
    expect(foundPack).toBeTruthy();
    expect(foundPack.source).toBe("project");

    expect(errors).toEqual([]);
  });

  test("thread /surface exposes built-in and project pack skills alongside user/project skills", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    const repoDir = path.join(tmpDir, "repo-surface-pack");
    initGitRepo(repoDir, "repo-surface-pack");

    const packsDir = path.join(repoDir, ".workbench", "packs");
    fs.mkdirSync(packsDir, { recursive: true });
    fs.writeFileSync(
      path.join(packsDir, "surface-pack.workbench-pack.json"),
      JSON.stringify(
        {
          schema_version: 1,
          id: "surface-pack",
          name: "Surface Pack",
          version: "1.0.0",
          skills: [
            {
              name: "Surface Skill",
              command: "/surface-skill",
              description: "Project pack skill exposed on thread /surface.",
              content: "# Surface Skill\n\nCheck thread surface integration.\n",
            },
          ],
        },
        null,
        2
      )
    );

    const skillsDir = path.join(repoDir, ".workbench", "skills");
    fs.mkdirSync(skillsDir, { recursive: true });
    fs.writeFileSync(
      path.join(skillsDir, "project-local.md"),
      "# Project Local Skill\n\nFollow repository guidelines.\n"
    );

    const projectRes = await apiJson("POST", "/api/v1/projects", {
      path: repoDir,
    });
    expect(projectRes.status).toBeLessThan(300);
    const project = projectRes.json;

    const threadRes = await apiJson(
      "POST",
      `/api/v1/projects/${project.id}/threads`,
      { title: "Surface Pack Skills Thread" }
    );
    expect(threadRes.status).toBeLessThan(300);
    const thread = threadRes.json;

    const surfaceRes = await apiJson(
      "GET",
      `/api/v1/threads/${thread.id}/surface`
    );
    expect(surfaceRes.status).toBe(200);
    expect(surfaceRes.json).toBeTruthy();
    expect(Array.isArray(surfaceRes.json.skills)).toBe(true);
    expect(
      surfaceRes.json.skills.some(
        (s) => s.scope === "project" && s.name === "project-local.md"
      )
    ).toBe(true);

    expect(Array.isArray(surfaceRes.json.pack_skills)).toBe(true);
    const packSkillsByCommand = new Map(
      surfaceRes.json.pack_skills.map((s) => [s.command, s])
    );
    expect(packSkillsByCommand.has("/go-audit")).toBe(true);
    expect(packSkillsByCommand.has("/pr-checklist")).toBe(true);
    expect(packSkillsByCommand.has("/wave-plan")).toBe(true);

    const surfaceSkill = packSkillsByCommand.get("/surface-skill");
    expect(surfaceSkill).toBeTruthy();
    expect(surfaceSkill.pack_source).toBe("project");

    await page.goto(`${BASE}/#thread/${thread.id}`);
    // Loops now lives inside the header's More ▾ menu.
    await page.locator("[data-more-toggle]").click();
    await expect(page.locator("[data-loops-toggle]")).toBeVisible();
    await expect(page.locator("[data-loops-bar]")).toBeHidden();
    await page.locator("[data-loops-toggle]").click();
    await expect(page.locator("[data-loops-bar]")).toBeVisible();

    expect(errors).toEqual([]);
  });

  test("cross-model implement-review-fix loop UI captures review_harness/review_model and rejects them on verify-until-green", async ({
    page,
  }) => {
    const errors = attachErrorListeners(page);

    const repoDir = path.join(tmpDir, "repo-cross-review-loop");
    initGitRepo(repoDir, "repo-cross-review-loop");

    const projectRes = await apiJson("POST", "/api/v1/projects", {
      path: repoDir,
    });
    expect(projectRes.status).toBeLessThan(300);
    const project = projectRes.json;

    const threadRes = await apiJson(
      "POST",
      `/api/v1/projects/${project.id}/threads`,
      { title: "Cross-Model Loop UI Thread" }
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

    const kindSelect = page.locator("[data-loop-kind]");
    const reviewHarness = page.locator("[data-loop-review-harness]");
    const reviewModel = page.locator("[data-loop-review-model]");

    await expect(kindSelect).toHaveValue("verify-until-green");
    await expect(reviewHarness).toBeHidden();
    await expect(reviewModel).toBeHidden();

    await kindSelect.selectOption("implement-review-fix");
    await expect(kindSelect).toHaveValue("implement-review-fix");
    await expect(reviewHarness).toBeVisible();
    await expect(reviewModel).toBeVisible();

    await kindSelect.selectOption("verify-until-green");
    await expect(kindSelect).toHaveValue("verify-until-green");
    await expect(reviewHarness).toBeHidden();
    await expect(reviewModel).toBeHidden();

    // Assert zero console errors before the intentional 400 fetch below, which logs a Chromium resource error.
    expect(errors).toEqual([]);

    const rejectedRes = await apiJson(
      "POST",
      `/api/v1/threads/${thread.id}/loops`,
      {
        kind: "verify-until-green",
        goal: "reject review_model on verify-until-green",
        verify_command: "true",
        max_iterations: 2,
        review_model: "claude-opus-5-5",
      }
    );
    expect(rejectedRes.status).toBe(400);
    expect(rejectedRes.json && rejectedRes.json.error).toBeTruthy();
  });
});
