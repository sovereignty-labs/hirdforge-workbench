// Task 9.7 chromium DOM pass: the git panel.
//
// Real server, real git, built web/ shell in headless chromium. The panel's
// two operator-clicked merges are asserted as DOM STATE:
//
//   - update-from-base on a clean worktree: a fast-forward lands, the result
//     row carries git's own words + the head chip (cool machine evidence);
//   - merge-to-base: the thread's committed work appears ON BASE_BRANCH in
//     the primary tree (checked from the test process against the real
//     filesystem — the panel is the click, the tree is the truth);
//   - a conflicting update-from-base: loud failure text, and the worktree is
//     left mid-merge (MERGE_HEAD on disk) — the server never auto-resolves.
//
// The read-only project's refusal and the running-turn guard are Go-tested;
// the diff-surface assertion lives in workbench-shell.spec.js (a landed
// write shows up as untracked git truth).
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7861;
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

function git(cwd, ...args) {
  execFileSync("git", args, {
    cwd,
    stdio: "pipe",
    env: {
      ...process.env,
      GIT_AUTHOR_NAME: "wb-fixture",
      GIT_AUTHOR_EMAIL: "wb-fixture@example",
      GIT_COMMITTER_NAME: "wb-fixture",
      GIT_COMMITTER_EMAIL: "wb-fixture@example",
    },
  });
}

function commitFile(dir, name, content, msg) {
  fs.writeFileSync(path.join(dir, name), content);
  git(dir, "add", "-A");
  git(dir, "commit", "-m", msg);
}

async function startServer(go) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-git-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-git-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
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

let server, repoDir;
const consoleErrors = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  repoDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-git-repo-"));
  git(repoDir, "init");
  commitFile(repoDir, "a.txt", "one\n", "baseline");
  server = await startServer(go);
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
});

test("the git panel merges on the operator's click and stays loud on conflict", async ({
  page,
}) => {
  page.on("pageerror", (err) => consoleErrors.push(String(err)));
  page.on("console", (msg) => {
    // The deliberate 409 (the conflict path below) makes chromium log a
    // resource error; that response IS the assertion succeeding, not a
    // shell fault. Anything else is a failure.
    if (msg.type() === "error" && !msg.text().includes("409 (Conflict)")) {
      consoleErrors.push(msg.text());
    }
  });

  const proj = await post("/api/v1/projects", { path: repoDir });
  const th = await post(`/api/v1/projects/${proj.id}/threads`, { title: "panel" });
  const wt = th.worktree_path;

  // Base advances after the cut: the worktree is behind.
  commitFile(repoDir, "b.txt", "base-only\n", "base advances");

  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th.id}"]`).click();
  await page.locator("[data-git-toggle]").click();
  const panel = page.locator("[data-git-panel]");
  await expect(panel).toBeVisible();
  // The browser surface shows the path and never pretends an OS action:
  // no open-folder affordance without the desktop bridge.
  await expect(panel.locator("[data-open-folder]")).toHaveCount(0);
  await expect(panel).toContainText(wt);

  // update-from-base: the clean worktree fast-forwards; the result row is
  // git's own words + the head chip, and the panel names the action.
  await panel.locator("[data-update-from-base]").click();
  const result = panel.locator("[data-git-result]");
  await expect(result).toBeVisible({ timeout: 15000 });
  await expect(result).toContainText("update-from-base");
  await expect(panel.locator("[data-git-output]")).toContainText("Fast-forward");
  await expect(panel.locator("[data-git-head]")).not.toHaveText("");
  expect(fs.existsSync(path.join(wt, "b.txt"))).toBe(true);

  // Thread work, committed; merge-to-base lands it on base in the primary
  // tree. (The operator clicked once — that is the whole ceremony.)
  commitFile(wt, "work.txt", "the thread's work\n", "thread work");
  await panel.locator("[data-diff-refresh]").click();
  await expect(panel.locator("[data-diff-ahead]")).toContainText("1 ahead");
  await panel.locator("[data-merge-to-base]").click();
  await expect(result).toContainText("merge-to-base");
  expect(fs.existsSync(path.join(repoDir, "work.txt"))).toBe(true);
  const onBase = execFileSync("git", ["branch", "--contains", "HEAD", "--list", "master"], {
    cwd: wt,
    encoding: "utf8",
  });
  expect(onBase).not.toBe(""); // base_branch carries the work now

  // A conflicting update-from-base: loud refusal, and the worktree is left
  // EXACTLY as git left it (mid-merge). No auto-resolve, no silent anything.
  commitFile(wt, "a.txt", "theirs: thread\n", "thread edit");
  commitFile(repoDir, "a.txt", "ours: base\n", "base edit");
  await panel.locator("[data-update-from-base]").click();
  const failure = panel.locator("[data-git-failure]");
  await expect(failure).toBeVisible({ timeout: 15000 });
  await expect(failure).toContainText("conflicted");
  await expect(failure).toContainText("mid-merge");
  await expect(page.locator("[data-view] .banner")).toBeVisible(); // the banner too
  const mergeHead = execFileSync("git", ["rev-parse", "-q", "--verify", "MERGE_HEAD"], {
    cwd: wt,
    encoding: "utf8",
  }).trim();
  expect(mergeHead).toMatch(/^[0-9a-f]{40}$/);

  expect(consoleErrors).toEqual([]);
});
